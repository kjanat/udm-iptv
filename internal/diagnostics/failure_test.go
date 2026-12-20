package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
)

var (
	errOutputUnavailable = errors.New("output unavailable")
	errCaptureFailed     = errors.New("capture failed at 192.168.1.1")
	errRecordFailure     = errors.New("failure")
	errDiskFull          = errors.New("disk full")
	errJournalctlExited  = errors.New("exit status 1")
)

type failedOutput struct{ err error }

func TestJournalOutputBoundStartsOnTheFirstWholeLineAfterTheCut(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name               string
		limit              int
		writes             []string
		want               string
		discardedLeadBytes int
	}{
		{"within the limit", 8, []string{"one\n", "two\n"}, "one\ntwo\n", 0},
		{"later write cuts a buffered line", 8, []string{"one\ntwo\n", "three\n"}, "three\n", 8},
		{"later write cuts right after a newline", 8, []string{"one\ntwo\n", "six\n"}, "two\nsix\n", 4},
		{"one write longer than the limit", 8, []string{"one\ntwo\nthree\n"}, "three\n", 8},
		{"write of exactly the limit after a partial line", 8, []string{"on", "e\nthree\n"}, "three\n", 4},
		{"write of exactly the limit after a whole line", 8, []string{"on\n", "e\nthree\n"}, "e\nthree\n", 3},
		{"no newline in the window", 8, []string{"192.168.1.15 up"}, " up", 12},
		{"no newline or token boundary in the window", 4, []string{"192.168.1.15"}, "", 12},
		{"no limit", 0, []string{"one\n"}, "", 4},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			output := &boundedJournal{limit: testCase.limit}
			for _, write := range testCase.writes {
				if n, err := output.Write([]byte(write)); n != len(write) || err != nil {
					t.Fatal(n, err)
				}
			}
			if output.String() != testCase.want || output.discardedLeadingBytes() != testCase.discardedLeadBytes {
				t.Fatalf("bounded journal = %q after discarding %d bytes, want %q after %d", output.String(), output.discardedLeadingBytes(), testCase.want, testCase.discardedLeadBytes)
			}
		})
	}
}

func TestJournalStderrReportStartsOnTheFirstWholeLineAfterTheCut(t *testing.T) {
	t.Parallel()
	stderr := &boundedJournal{limit: 8}
	if _, err := stderr.Write([]byte("one\ntwo\nthree\n")); err != nil {
		t.Fatal(err)
	}
	err := journalCommandError(errJournalctlExited, stderr)
	assertDiagnosticDetails(t, err.Error(), `journalctl stderr "three"`, "discarded 8 leading stderr bytes")
}

func (output failedOutput) Write([]byte) (int, error) { return 0, output.err }

func TestFailureReportPropagatesOutputError(t *testing.T) {
	want := errOutputUnavailable
	err := (&Collector{}).ReportFailure(context.Background(), failedOutput{want})
	if !errors.Is(err, want) || !strings.Contains(err.Error(), "header") {
		t.Fatalf("lost output error: %v", err)
	}
}

func TestFailureRecordingAttemptsBothFormats(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "report.jsonl")
	if err := atomicfile.Write(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := RecordFailure(Options{TextPath: directory, JSONPath: path}, errCaptureFailed)
	if err == nil || !strings.Contains(err.Error(), "record capture failure") {
		t.Fatal("missing text failure")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var event Event
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	if event.Type != "failed" || !strings.Contains(event.Message, "192.168.1.1") {
		t.Fatal("missing or unsafe failure record")
	}
}

func TestFailureRecordingRejectsSymlink(t *testing.T) {
	directory := t.TempDir()
	target, link := filepath.Join(directory, "target"), filepath.Join(directory, "report")
	if err := atomicfile.Write(target, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := RecordFailure(Options{TextPath: link}, errRecordFailure); err == nil {
		t.Fatal("followed symlink")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "unchanged" {
		t.Fatal("modified symlink target")
	}
}

func TestAppendFailurePropagatesWriteError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report")
	if err := atomicfile.Write(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := errDiskFull
	err := appendFailure(path, func(io.Writer) error { return want })
	if !errors.Is(err, want) {
		t.Fatalf("lost write error: %v", err)
	}
}
