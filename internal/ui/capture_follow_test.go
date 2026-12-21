package ui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/diagnostics"
)

type renderedCaptureState struct {
	viewportContent      string
	status               []string
	structured           bool
	done                 bool
	failed               bool
	finalSnapshotPartial bool
	completion           time.Time
}

func renderedCaptureStateOf(model captureModel) renderedCaptureState {
	return renderedCaptureState{
		viewportContent:      model.viewport.GetContent(),
		status:               model.status,
		structured:           model.structured,
		done:                 model.done,
		failed:               model.failed,
		finalSnapshotPartial: model.finalSnapshotPartial,
		completion:           model.completion,
	}
}

func tickCaptureModel(t *testing.T, model tea.Model) captureModel {
	t.Helper()
	updated, _ := model.Update(captureTick(time.Now()))
	result, ok := updated.(captureModel)
	if !ok {
		t.Fatalf("Update() returned %T, want captureModel", updated)
	}

	return result
}

func freshlyReadCaptureState(t *testing.T, path string) renderedCaptureState {
	t.Helper()

	return renderedCaptureStateOf(tickCaptureModel(t, NewCaptureModel(path, time.Time{}, 0)))
}

func requireSameRenderedCapture(t *testing.T, step string, incremental captureModel, path string) {
	t.Helper()
	got := renderedCaptureStateOf(incremental)
	want := freshlyReadCaptureState(t, path)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: incremental viewer state\n%#v\nwant full read\n%#v", step, got, want)
	}
}

func appendToCaptureFile(t *testing.T, path, content string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func snapshotJSONLines(t *testing.T) []string {
	t.Helper()

	lines := strings.SplitAfter(snapshotJSON(t), "\n")

	return lines[:len(lines)-1]
}

func TestCaptureViewerReadsOnlyAppendedBytes(t *testing.T) {
	t.Parallel()
	lines := snapshotJSONLines(t)
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	appendToCaptureFile(t, path, lines[0]+lines[1])
	model := tickCaptureModel(t, NewCaptureModel(path, time.Time{}, 0))
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	unreadable := strings.Repeat(" ", len(lines[0])-1) + "\n"
	if _, err := file.WriteAt([]byte(unreadable), 0); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	appendToCaptureFile(t, path, lines[2])
	model = tickCaptureModel(t, model)
	want := strings.Join(timeline(parseCapture(lines[0]+lines[1]+lines[2])), "\n")
	if got := model.viewport.GetContent(); got != want {
		t.Fatalf("viewer read bytes before its offset again:\n%s\nwant\n%s", got, want)
	}
}

func TestCaptureViewerAppendsMatchFullRead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	appendToCaptureFile(t, path, "")
	model := NewCaptureModel(path, time.Time{}, 0)
	content := ""
	for index, line := range snapshotJSONLines(t) {
		appendToCaptureFile(t, path, line)
		content += line
		incremental := tickCaptureModel(t, model)
		model = incremental
		requireSameRenderedCapture(t, "append "+line, incremental, path)
		if want := strings.Join(timeline(parseCapture(content)), "\n"); incremental.viewport.GetContent() != want {
			t.Fatalf("append %d: timeline\n%s\nwant\n%s", index, incremental.viewport.GetContent(), want)
		}
	}
	final := tickCaptureModel(t, model)
	if !final.done || final.completion.IsZero() {
		t.Fatalf("done=%t completion=%s after the completed event", final.done, final.completion)
	}
}

func TestCaptureViewerJoinsLineSplitAcrossTicks(t *testing.T) {
	t.Parallel()
	lines := snapshotJSONLines(t)
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	appendToCaptureFile(t, path, "udm-iptv diagnostics\n"+lines[0])
	model := tickCaptureModel(t, NewCaptureModel(path, time.Time{}, 0))
	requireSameRenderedCapture(t, "first line", model, path)
	third := len(lines[1]) / 3
	for index, piece := range []string{lines[1][:third], lines[1][third : 2*third], lines[1][2*third:]} {
		appendToCaptureFile(t, path, piece)
		model = tickCaptureModel(t, model)
		requireSameRenderedCapture(t, "piece "+strconv.Itoa(index), model, path)
	}
	if !strings.Contains(model.viewport.GetContent(), "service active/running") {
		t.Fatalf("snapshot split across ticks is missing:\n%s", model.viewport.GetContent())
	}
}

func TestCaptureViewerReloadsTruncatedFile(t *testing.T) {
	t.Parallel()
	lines := snapshotJSONLines(t)
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	appendToCaptureFile(t, path, strings.Join(lines, ""))
	model := tickCaptureModel(t, NewCaptureModel(path, time.Time{}, 0))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(lines[0] + lines[2]); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	model = tickCaptureModel(t, model)
	requireSameRenderedCapture(t, "truncated", model, path)
	if model.done {
		t.Fatal("truncated capture still reports the completed event of its earlier content")
	}
}

func TestCaptureViewerReloadsReplacedFile(t *testing.T) {
	t.Parallel()
	lines := snapshotJSONLines(t)
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	appendToCaptureFile(t, path, lines[0]+lines[1])
	model := tickCaptureModel(t, NewCaptureModel(path, time.Time{}, 0))
	replacement := lines[0] + lines[2] + lines[3] + lines[4]
	if err := atomicfile.Write(path, []byte(replacement), 0o600); err != nil {
		t.Fatal(err)
	}
	model = tickCaptureModel(t, model)
	requireSameRenderedCapture(t, "replaced", model, path)
	if want := strings.Join(timeline(parseCapture(replacement)), "\n"); model.viewport.GetContent() != want {
		t.Fatalf("replaced capture timeline\n%s\nwant\n%s", model.viewport.GetContent(), want)
	}
}

func TestCaptureViewerFollowsSanitizedFailedCapture(t *testing.T) {
	t.Parallel()
	stamp := time.Date(2026, time.September, 18, 20, 0, 0, 0, time.UTC)
	snapshot := &diagnostics.Snapshot{}
	snapshot.Service.ActiveState, snapshot.Service.SubState = "active", "running"
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	model := NewCaptureModel(path, time.Time{}, 0)
	for _, event := range []diagnostics.Event{
		{Time: stamp, Type: diagnostics.EventInitial, Privacy: diagnostics.PrivacySanitized, Snapshot: snapshot},
		{Time: stamp.Add(time.Second), Type: diagnostics.EventLog, Source: "improxy", Log: "joined 239.1.1.1", AddressOrder: []string{"192.0.2.1", "192.0.2.9"}},
		{Time: stamp.Add(2 * time.Second), Type: diagnostics.EventFailed, Message: "journal unavailable"},
	} {
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		appendToCaptureFile(t, path, "{malformed\n"+string(encoded)+"\n")
		incremental := tickCaptureModel(t, model)
		model = incremental
		requireSameRenderedCapture(t, event.Type, incremental, path)
		if event.Type == diagnostics.EventLog && !slices.Contains(incremental.status, "Original IPv4 order: 192.0.2.1 < 192.0.2.9") {
			t.Fatalf("status %q lacks the address order of the last event", incremental.status)
		}
	}
	final := tickCaptureModel(t, model)
	if final.status[len(final.status)-1] != "Privacy: "+diagnostics.PrivacySanitized || !final.failed || final.done {
		t.Fatalf("status %q failed=%t done=%t", final.status, final.failed, final.done)
	}
	if !strings.Contains(final.viewport.GetContent(), "log improxy: joined 239.1.1.1") {
		t.Fatalf("log event is missing:\n%s", final.viewport.GetContent())
	}
}

func TestCaptureViewerTickWithoutNewBytesKeepsView(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	appendToCaptureFile(t, path, strings.Join(snapshotJSONLines(t)[:3], ""))
	first := tickCaptureModel(t, NewCaptureModel(path, time.Time{}, 0))
	second := tickCaptureModel(t, first)
	if !reflect.DeepEqual(renderedCaptureStateOf(first), renderedCaptureStateOf(second)) {
		t.Fatalf("unchanged file changed the view:\n%#v\n%#v", renderedCaptureStateOf(first), renderedCaptureStateOf(second))
	}
	requireSameRenderedCapture(t, "unchanged", second, path)
}

func TestCaptureViewerFollowsTextCapture(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "capture.txt")
	model := NewCaptureModel(path, time.Time{}, 0)
	for _, piece := range []string{
		"udm-iptv diagnostics\nCapture started with expected completion 2026-09-18T20:15:00Z\n",
		"\n=== Initial snapshot ===\nservice active",
		"/running\n",
		"\nCapture completed: Capture finished.",
	} {
		appendToCaptureFile(t, path, piece)
		incremental := tickCaptureModel(t, model)
		model = incremental
		requireSameRenderedCapture(t, "text "+piece, incremental, path)
	}
	final := tickCaptureModel(t, model)
	if !final.done || final.structured || final.completion.IsZero() || !strings.HasSuffix(final.viewport.GetContent(), "Capture completed: Capture finished.") {
		t.Fatalf("done=%t structured=%t completion=%s content:\n%s", final.done, final.structured, final.completion, final.viewport.GetContent())
	}
}

func TestCaptureViewerWaitsForMissingFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	model := tickCaptureModel(t, NewCaptureModel(path, time.Time{}, 0))
	if model.viewport.GetContent() != "" || model.structured {
		t.Fatalf("missing capture rendered %q", model.viewport.GetContent())
	}
	appendToCaptureFile(t, path, snapshotJSONLines(t)[0])
	model = tickCaptureModel(t, model)
	requireSameRenderedCapture(t, "created", model, path)
}

func TestCaptureViewerIgnoresUnreadablePath(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	appendToCaptureFile(t, filepath.Join(path, "entry"), "data\n")
	model := tickCaptureModel(t, NewCaptureModel(path, time.Time{}, 0))
	if model.viewport.GetContent() != "" || model.done || model.failed {
		t.Fatalf("unreadable capture rendered %q done=%t failed=%t", model.viewport.GetContent(), model.done, model.failed)
	}
}
