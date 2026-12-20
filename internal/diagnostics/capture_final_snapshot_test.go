package diagnostics

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
)

func installSnapshotFixture(t *testing.T, dpkgQueryBody string) Collector {
	t.Helper()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	installJournalScript(t, "exec "+sleep+" 30\n")
	bin := os.Getenv("PATH")
	script := "#!/bin/sh\nSLEEP=" + sleep + "\nCOUNT=" + filepath.Join(bin, "dpkg-query.count") + "\n" + dpkgQueryBody
	if err := atomicfile.Write(filepath.Join(bin, "dpkg-query"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	settings := config.DefaultKPN()
	settings.WAN.Interface = "test-wan"
	settings.LAN.Interfaces = []string{"br0"}
	if err := config.Save(path, settings); err != nil {
		t.Fatal(err)
	}

	return Collector{ConfigPath: path, StateDir: t.TempDir()}
}

func readCaptureEvents(t *testing.T, path string) []Event {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeIgnoringError(file)
	var events []Event
	scanner := bufio.NewScanner(file)
	scanner.Buffer(nil, 16<<20)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}

	return events
}

const slowSecondPackageQuery = `count=0
[ -f "$COUNT" ] && read count < "$COUNT"
count=$((count + 1))
echo "$count" > "$COUNT"
[ "$count" -ge 2 ] && exec "$SLEEP" 1.5
exit 1
`

func TestCaptureGivesTheFinalSnapshotItsOwnBudgetAfterTheCaptureWindow(t *testing.T) {
	collector := installSnapshotFixture(t, slowSecondPackageQuery)
	options := Options{Capture: time.Second, Verbosity: "summary", JSONPath: filepath.Join(t.TempDir(), "capture.jsonl")}
	if err := atomicfile.Write(options.JSONPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := collector.Capture(t.Context(), options); err != nil {
		t.Fatal(err)
	}
	if status := readCaptureStatus(t, options); status.Type != EventCompleted {
		t.Fatalf("capture status = %+v, want completed", status)
	}
	finals := 0
	for _, event := range readCaptureEvents(t, options.JSONPath) {
		switch {
		case event.Type == EventFinal && event.Snapshot != nil:
			finals++
		case event.Type == EventTimeout, event.Type == EventError:
			t.Fatalf("slow final snapshot produced %s: %s", event.Type, event.Message)
		}
	}
	if finals != 1 {
		t.Fatalf("final snapshots = %d, want 1", finals)
	}
}

func TestCaptureStartedEventStatesTheWorstCaseEnd(t *testing.T) {
	installJournalScript(t, "exit 0\n")
	options := Options{Capture: time.Minute, JSONPath: filepath.Join(t.TempDir(), "capture.jsonl")}
	if err := atomicfile.Write(options.JSONPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	collector := Collector{ConfigPath: filepath.Join(t.TempDir(), "missing.json")}
	if err := collector.Capture(t.Context(), options); err == nil {
		t.Fatal("missing configuration unexpectedly produced a snapshot")
	}
	want := options.Capture + liveJournalDrainTimeoutAfterStop + finalSnapshotCollectionTimeout + finalSnapshotResultWaitAfterCollectionTimeout
	started := readCaptureEvents(t, options.JSONPath)[0]
	status := readCaptureStatus(t, options)
	for name, event := range map[string]Event{"capture": started, "status": status} {
		if event.Type != EventStarted || event.Deadline.Sub(event.Time) != want {
			t.Fatalf("%s started event: deadline %s after start, want %s: %+v", name, event.Deadline.Sub(event.Time), want, event)
		}
		assertDiagnosticDetails(t, event.Message, "expected completion "+event.Deadline.Format(time.RFC3339))
	}
}

func finalizeCaptureEvents(ctx context.Context, t *testing.T, collector Collector, budget finalSnapshotTimeBudget) []Event {
	t.Helper()
	var events []Event
	if err := collector.finalizeCapture(ctx, budget, func(event Event) error { events = append(events, event); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[len(events)-1].Type != EventCompleted {
		t.Fatalf("final snapshot did not complete the capture: %+v", events)
	}

	return events
}

func TestFinalSnapshotPastItsCollectionBudgetIsPartial(t *testing.T) {
	collector := installSnapshotFixture(t, "exec \"$SLEEP\" 5\n")
	events := finalizeCaptureEvents(t.Context(), t, collector, finalSnapshotTimeBudget{collection: 200 * time.Millisecond, resultWaitAfterCollection: 5 * time.Second})
	if len(events) != 2 || events[0].Type != EventPartialFinal || events[0].Snapshot == nil {
		t.Fatalf("budget overrun was not a partial final snapshot: %+v", events)
	}
	assertDiagnosticDetails(t, events[0].Message, "exceeded its 200ms budget")
	if events[0].Snapshot.Service.Errors["package"] == "" {
		t.Fatalf("interrupted package query left no error: %+v", events[0].Snapshot.Service.Errors)
	}
	assertDiagnosticDetails(t, RenderEvent(events[0]), PartialFinalSnapshotHeading, "exceeded its 200ms budget", "Snapshot time")
}

func TestFinalSnapshotWithoutAResultInTimeIsPartialWithoutData(t *testing.T) {
	collector := installSnapshotFixture(t, "\"$SLEEP\" 1 &\nwait\n")
	events := finalizeCaptureEvents(t.Context(), t, collector, finalSnapshotTimeBudget{collection: 100 * time.Millisecond, resultWaitAfterCollection: 100 * time.Millisecond})
	if len(events) != 2 || events[0].Type != EventPartialFinal || events[0].Snapshot != nil {
		t.Fatalf("missing result was not a partial final snapshot without data: %+v", events)
	}
	assertDiagnosticDetails(t, events[0].Message, "returned no data within 200ms", context.DeadlineExceeded.Error())
	rendered := RenderEvent(events[0])
	assertDiagnosticDetails(t, rendered, PartialFinalSnapshotHeading, "returned no data within 200ms")
	if strings.Contains(rendered, "Snapshot time") {
		t.Fatalf("partial final snapshot without data rendered a snapshot:\n%s", rendered)
	}
}

func TestSignalDuringTheFinalSnapshotStopsTheCapture(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	collector := Collector{ConfigPath: filepath.Join(t.TempDir(), "missing.json")}
	events := finalizeCaptureEvents(ctx, t, collector, finalSnapshotTimeBudget{collection: time.Second, resultWaitAfterCollection: time.Second})
	if len(events) != 1 || events[0].Message != "Capture stopped by signal during the final snapshot." {
		t.Fatalf("signal during the final snapshot: %+v", events)
	}
}

func TestCaptureEvidenceFinishAfterTheDeadlineWaitsForTheStoppedJournalToClose(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	logs := make(chan Event, 1)
	stopped := make(chan struct{})
	go func() {
		<-stopped
		time.Sleep(50 * time.Millisecond)
		logs <- Event{Type: EventLog, Source: "journalctl stderr", Log: "written after journalctl stopped"}
		close(logs)
	}()
	evidence := captureEvidence{markers: &markerReader{path: filepath.Join(t.TempDir(), "absent")}, logs: logs, stopLogs: func() { close(stopped) }}
	var events []Event
	if err := evidence.finish(ctx, func(event Event) error { events = append(events, event); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Log != "written after journalctl stopped" {
		t.Fatalf("drain after the capture deadline lost the late journal event or reported cancellation: %+v", events)
	}
	if strings.Contains(events[0].Message, "cancelled") {
		t.Fatalf("drain reported cancellation: %+v", events[0])
	}
}
