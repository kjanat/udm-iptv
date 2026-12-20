package telemetry

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/config/configtest"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

func newReporterWithSavedTelemetry(t *testing.T, telemetry config.Telemetry) *Reporter {
	t.Helper()
	r, _ := newRecordingReporter(t, testSettings())
	t.Cleanup(r.Close)
	r.configPath = filepath.Join(t.TempDir(), "config.json")
	saveTelemetryForReporter(t, r, telemetry)

	return r
}

func saveTelemetryForReporter(t *testing.T, r *Reporter, telemetry config.Telemetry) {
	t.Helper()
	value := configtest.Custom()
	value.Telemetry = telemetry
	if err := config.Save(r.configPath, value); err != nil {
		t.Fatal(err)
	}
}

func writeSubprocessOutput(t *testing.T, writer io.Writer, output string) {
	t.Helper()
	if _, err := io.WriteString(writer, output); err != nil {
		t.Fatal(err)
	}
}

func overwriteTheConfigurationFileInPlace(t *testing.T, path string, contents []byte) {
	t.Helper()
	directory, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = directory.Close() }()
	file, err := directory.OpenFile(filepath.Base(path), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertProxyOutputTail(t *testing.T, r *Reporter, want string) {
	t.Helper()
	if got := string(r.outputTails["proxy"].bytes()); got != want {
		t.Fatalf("proxy output tail = %q, want %q", got, want)
	}
}

func TestLineWriterKeepsTheOutputTailWhileTheSavedConfigurationIsUnparsable(t *testing.T) {
	r := newReporterWithSavedTelemetry(t, testSettings())
	writer := r.LineWriter(t.Context(), "proxy")
	writeSubprocessOutput(t, writer, "before the rewrite\n")
	if err := atomicfile.Write(r.configPath, []byte(`{"profile":`), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	writeSubprocessOutput(t, writer, "during the rewrite\n")
	assertProxyOutputTail(t, r, "before the rewrite\nduring the rewrite\n")
}

func TestLineWriterKeepsTheOutputTailWhileTheSavedConfigurationIsMissing(t *testing.T) {
	r := newReporterWithSavedTelemetry(t, testSettings())
	writer := r.LineWriter(t.Context(), "proxy")
	writeSubprocessOutput(t, writer, "before the removal\n")
	if err := os.Remove(r.configPath); err != nil {
		t.Fatal(err)
	}
	writeSubprocessOutput(t, writer, "after the removal\n")
	assertProxyOutputTail(t, r, "before the removal\nafter the removal\n")
}

func TestLineWriterParsesTheSavedConfigurationOnlyAfterTheFileChanges(t *testing.T) {
	r := newReporterWithSavedTelemetry(t, testSettings())
	writer := r.LineWriter(t.Context(), "proxy")
	writeSubprocessOutput(t, writer, "first chunk\n")
	saved, err := os.ReadFile(r.configPath)
	if err != nil {
		t.Fatal(err)
	}
	optedOutWithTheSameSize := bytes.Replace(saved, []byte(`"logs": true`), []byte(`"logs":false`), 1)
	if bytes.Equal(optedOutWithTheSameSize, saved) || len(optedOutWithTheSameSize) != len(saved) {
		t.Fatalf("saved configuration has no logs switch to flip in place:\n%s", saved)
	}
	before, err := os.Stat(r.configPath)
	if err != nil {
		t.Fatal(err)
	}
	overwriteTheConfigurationFileInPlace(t, r.configPath, optedOutWithTheSameSize)
	if err := os.Chtimes(r.configPath, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	const chunksWrittenWhileTheFileLooksUnchanged = 100
	want := "first chunk\n" + strings.Repeat("unchanged file\n", chunksWrittenWhileTheFileLooksUnchanged)
	for range chunksWrittenWhileTheFileLooksUnchanged {
		writeSubprocessOutput(t, writer, "unchanged file\n")
	}
	assertProxyOutputTail(t, r, want)
	if err := os.Chtimes(r.configPath, before.ModTime(), before.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	writeSubprocessOutput(t, writer, "after the opt-out\n")
	assertProxyOutputTail(t, r, "")
}

func TestLineWriterClearsTheOutputTailOnOptOutAndResumesOnOptIn(t *testing.T) {
	logsOff := testSettings()
	logsOff.Logs = false
	for name, optOut := range map[string]config.Telemetry{
		"logs category off":  logsOff,
		"reporting declined": testSettings().WithRecordedReportingAnswer(false),
	} {
		t.Run(name, func(t *testing.T) {
			r := newReporterWithSavedTelemetry(t, testSettings())
			writer := r.LineWriter(t.Context(), "proxy")
			writeSubprocessOutput(t, writer, "before the opt-out\n")
			saveTelemetryForReporter(t, r, optOut)
			writeSubprocessOutput(t, writer, "after the opt-out\n")
			assertProxyOutputTail(t, r, "")
			saveTelemetryForReporter(t, r, testSettings())
			writeSubprocessOutput(t, writer, "after the opt-in\n")
			assertProxyOutputTail(t, r, "after the opt-in\n")
		})
	}
}
