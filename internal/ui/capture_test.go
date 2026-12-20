package ui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/diagnostics"
)

func TestCaptureCompletion(t *testing.T) {
	t.Parallel()
	want := time.Date(2026, time.September, 14, 13, 15, 6, 0, time.UTC)
	got := captureCompletion("Capture started; expected completion 2026-09-14T13:15:06Z\n")
	if !got.Equal(want) {
		t.Fatalf("captureCompletion() = %s, want %s", got, want)
	}
	jsonValue := captureCompletion(`{"message":"Capture started; expected completion 2026-09-14T13:15:06Z"}`)
	if !jsonValue.Equal(want) {
		t.Fatalf("captureCompletion(JSON) = %s, want %s", jsonValue, want)
	}
}

func TestCaptureModelRecognizesFailure(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "capture.txt")
	err := atomicfile.Write(path, []byte("Capture failed: journal unavailable\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	model := NewCaptureModel(path, time.Time{}, 0)
	updated, _ := model.Update(captureTick(time.Now()))
	result, ok := updated.(captureModel)
	if !ok {
		t.Fatalf("Update() returned %T, want captureModel", updated)
	}
	if !result.failed {
		t.Fatal("failed capture was not recognized")
	}
}

func TestCaptureModelRecognizesTimeout(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "capture.txt")
	err := atomicfile.Write(path, []byte("Capture timed out: collector stalled\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	model := NewCaptureModel(path, time.Time{}, 0)
	updated, _ := model.Update(captureTick(time.Now()))
	result, ok := updated.(captureModel)
	if !ok {
		t.Fatalf("Update() returned %T, want captureModel", updated)
	}
	if !result.failed {
		t.Fatal("timed-out capture was not recognized")
	}
}

func refreshedCaptureModel(t *testing.T, name, content string) captureModel {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := atomicfile.Write(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	updated, _ := NewCaptureModel(path, time.Time{}, 0).Update(captureTick(time.Now()))
	result, ok := updated.(captureModel)
	if !ok {
		t.Fatalf("Update() returned %T, want captureModel", updated)
	}

	return result
}

func TestCaptureModelSeparatesPartialFinalSnapshotFromFailure(t *testing.T) {
	t.Parallel()
	partialText := "\n" + diagnostics.PartialFinalSnapshotHeading + "\nFinal snapshot collection exceeded its 14s budget\n\nCapture completed: Capture finished.\n"
	for _, fixture := range []struct {
		name, file, content string
		partial             bool
	}{
		{"structured partial", "capture.jsonl", `{"type":"partial-final","message":"Final snapshot returned no data within 15s"}` + "\n" + `{"type":"completed","message":"Capture finished."}` + "\n", true},
		{"text partial", "capture.txt", partialText, true},
		{"structured complete", "capture.jsonl", `{"type":"final","snapshot":{}}` + "\n" + `{"type":"completed","message":"Capture finished."}` + "\n", false},
		{"text complete", "capture.txt", "\n=== Final snapshot ===\n\nCapture completed: Capture finished.\n", false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()
			model := refreshedCaptureModel(t, fixture.file, fixture.content)
			if !model.done || model.failed || model.finalSnapshotPartial != fixture.partial {
				t.Fatalf("done=%t failed=%t partial=%t, want done, not failed, partial=%t", model.done, model.failed, model.finalSnapshotPartial, fixture.partial)
			}
			header := model.header()
			if !strings.Contains(header, "capture complete") || strings.Contains(header, "final snapshot partial") != fixture.partial {
				t.Fatalf("header %q does not report partial=%t", header, fixture.partial)
			}
		})
	}
}
