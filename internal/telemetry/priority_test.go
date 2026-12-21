package telemetry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/config/configtest"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

func TestRoutineSuccessDoesNotConsumeTelemetry(t *testing.T) {
	r, transport := newRecordingReporter(t, testSettings())
	for _, operation := range []string{"dhcp.renew", "dhcp.leasefail", "dhcp.nak", "service.health"} {
		if err := r.Run(t.Context(), operation, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	r.Close()
	if got := countProducts(transport.events); got != (productCounts{}) {
		t.Fatalf("routine successes consumed telemetry: %+v", got)
	}
}

func TestFailedRenewalRetainsErrorTraceAndOutput(t *testing.T) {
	r, transport := newRecordingReporter(t, testSettings())
	_ = r.Run(t.Context(), "dhcp.renew", func(ctx context.Context) error {
		_, _ = io.WriteString(r.LineWriter(ctx, "udhcpc"), "renewal evidence\n")
		return errOperationFailed
	})
	r.Close()
	got := countProducts(transport.events)
	if got.failures != 1 || got.traces != 1 || got.logs != 1 {
		t.Fatalf("failed renewal lost telemetry: %+v", got)
	}
	failure := failureEvents(transport.events)[0]
	if len(failure.Attachments) != 1 || string(failure.Attachments[0].Payload) != "renewal evidence\n" {
		t.Fatal("failed renewal lost subprocess evidence")
	}
}

func TestWarningCoalescingSurvivesProcesses(t *testing.T) {
	directory := t.TempDir()
	now := time.Now()
	for index := range 10 {
		r := &Reporter{stateDir: directory}
		got := r.warningOccurrences("DHCP retry", now)
		if (index == 0 && got != 1) || (index > 0 && got != 0) {
			t.Fatalf("warning %d count = %d", index, got)
		}
	}
	r := &Reporter{stateDir: directory}
	if got := r.warningOccurrences("DHCP retry", now.Add(warningInterval)); got != 10 {
		t.Fatalf("coalesced count = %d, want 10", got)
	}
	if got := r.warningOccurrences("different failure", now); got != 1 {
		t.Fatal("a distinct warning was suppressed")
	}
}

func TestWarningCoalescingStartsOverAfterMalformedState(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		content []byte
	}{
		{"truncated JSON", []byte(`{"a":{"sent":`)},
		{"oversized state", bytes.Repeat([]byte(" "), warningFileSize+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			if err := atomicfile.Write(filepath.Join(directory, "telemetry-warnings.rate"), test.content, filemode.PrivateFile); err != nil {
				t.Fatal(err)
			}
			r := &Reporter{stateDir: directory}
			if got := r.warningOccurrences("DHCP retry", time.Now()); got != 1 {
				t.Fatalf("first warning over malformed state count = %d, want 1", got)
			}
			if got := r.warningOccurrences("DHCP retry", time.Now()); got != 0 {
				t.Fatalf("repeat warning after the rewrite count = %d, want 0", got)
			}
		})
	}
}

func TestWarningCoalescingReadsStateFollowedByStaleBytesFromALongerRewrite(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	now := time.Now()
	digest := sha256.Sum256([]byte("DHCP retry"))
	state, err := json.Marshal(map[string]warningRecord{hex.EncodeToString(digest[:]): {Sent: now.Add(-warningInterval), Pending: 4}})
	if err != nil {
		t.Fatal(err)
	}
	content := append(append(state, '\n'), []byte(`"stale":{"sent":"2026-01-01T00:00:00Z","pending":9}}`+"\n")...)
	if err := atomicfile.Write(filepath.Join(directory, "telemetry-warnings.rate"), content, filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	r := &Reporter{stateDir: directory}
	if got := r.warningOccurrences("DHCP retry", now); got != 5 {
		t.Fatalf("coalesced count over stale trailing bytes = %d, want 5", got)
	}
}

func TestPersistedWarningReportsAnUnencodableTimeAndLeavesTheStateFile(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	r := &Reporter{stateDir: directory}
	now := time.Now()
	if got := r.warningOccurrences("DHCP retry", now); got != 1 {
		t.Fatalf("first warning count = %d, want 1", got)
	}
	path := filepath.Join(directory, "telemetry-warnings.rate")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := persistedWarning(directory, "unencodable", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil || !strings.Contains(err.Error(), "encode warnings") {
		t.Fatalf("warning at year 10000 = %v, want an encode failure", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("failed encode altered warnings: %q, %v", after, err)
	}
}

func TestWarningRecordsReportAReadFailure(t *testing.T) {
	t.Parallel()
	if _, err := loadWarningRecordsOrStartOverWhenMalformed(iotest.ErrReader(errInjectedStateFileFailure)); !errors.Is(err, errInjectedStateFileFailure) {
		t.Fatalf("load over a failing reader = %v", err)
	}
}

func TestSubprocessTailIsBoundedAndIndependentOfLogBudget(t *testing.T) {
	r, transport := newRecordingReporter(t, testSettings())
	r.counts["logs"], r.window = logsPerMinute, time.Now()
	writer := r.LineWriter(t.Context(), "proxy")
	prefix := bytes.Repeat([]byte("old\n"), outputTailLimit)
	_, _ = writer.Write(prefix)
	_, _ = io.WriteString(writer, "last failure\n")
	want := append(bytes.Clone(prefix), []byte("last failure\n")...)
	got := failureOutput(t, r, transport)
	const restOfTheLineThatTheLimitCut = "ld\n"
	if !bytes.Equal(got, want[len(want)-outputTailLimit+len(restOfTheLineThatTheLimitCut):]) {
		t.Fatal("tail limit discarded the newest failure evidence")
	}
	if countProducts(transport.events).logs != 0 {
		t.Fatal("subprocess output consumed the exhausted log budget")
	}
}

func TestBufferedOutputHonorsLogRevocation(t *testing.T) {
	r, transport := newRecordingReporter(t, testSettings())
	_, _ = io.WriteString(r.LineWriter(t.Context(), "proxy"), "before opt-out\n")
	r.configPath = filepath.Join(t.TempDir(), "config.json")
	value := configtest.Custom()
	value.Telemetry = testSettings()
	value.Telemetry.Logs = false
	if err := config.Save(r.configPath, value); err != nil {
		t.Fatal(err)
	}
	r.failure(t.Context(), "daemon", errOperationFailed, false)
	r.Close()
	failures := failureEvents(transport.events)
	if len(failures) != 1 || len(failures[0].Attachments) != 0 {
		t.Fatal("log opt-out did not remove buffered subprocess attachments")
	}
}
