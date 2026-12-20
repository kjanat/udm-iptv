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

func assertLongProxyOutputTail(t *testing.T, r *Reporter, want string) {
	t.Helper()
	const shownBytes = 40
	if got := string(r.outputTails["proxy"].bytes()); got != want {
		t.Fatalf("proxy output tail of %d bytes starts with %q, want %d bytes starting with %q", len(got), got[:min(len(got), shownBytes)], len(want), want[:min(len(want), shownBytes)])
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

func TestOutputTailAttachmentStartsOnTheFirstWholeLineAfterTheLimitCutsThroughAnAddress(t *testing.T) {
	const lineBeforeTheAddress = "seen "
	for _, testCase := range []struct {
		name     string
		address  string
		fragment string
	}{
		{"IPv4", "192.168.1.15", "168.1.15"},
		{"MAC", "aa:bb:cc:dd:ee:ff", "bb:cc:dd:ee:ff"},
		{"IPv6", "2001:db8:42:7:aabb:ccff:fedd:eeff", "7:aabb:ccff:fedd:eeff"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			r, transport := newRecordingReporter(t, testSettings())
			writer := r.LineWriter(t.Context(), "proxy")
			lineWithTheAddress := lineBeforeTheAddress + testCase.address + " joined\n"
			discardedBytes := len(lineBeforeTheAddress) + len(testCase.address) - len(testCase.fragment)
			wholeLineAfterTheCut := strings.Repeat("z", outputTailLimit-len(lineWithTheAddress)+discardedBytes-1) + "\n"
			writeSubprocessOutput(t, writer, lineWithTheAddress)
			writeSubprocessOutput(t, writer, wholeLineAfterTheCut)
			if attachment := string(failureOutput(t, r, transport)); strings.Contains(attachment, testCase.fragment) || attachment != wholeLineAfterTheCut {
				t.Fatalf("output tail attachment starts with %q, want the whole line after the cut", attachment[:len(testCase.fragment)])
			}
		})
	}
}

func TestOutputTailKeepsTheFirstLineWhenTheLimitCutsRightAfterANewline(t *testing.T) {
	r, _ := newRecordingReporter(t, testSettings())
	defer r.Close()
	writer := r.LineWriter(t.Context(), "proxy")
	const discardedLine, keptLine = "discarded line\n", "kept line\n"
	filler := strings.Repeat("z", outputTailLimit-len(keptLine)-1) + "\n"
	writeSubprocessOutput(t, writer, discardedLine+keptLine)
	writeSubprocessOutput(t, writer, filler)
	assertLongProxyOutputTail(t, r, keptLine+filler)
}

func TestOutputTailWithoutANewlineInTheWindowStartsAtTheTokenBoundaryAfterTheCut(t *testing.T) {
	r, _ := newRecordingReporter(t, testSettings())
	defer r.Close()
	writer := r.LineWriter(t.Context(), "proxy")
	const lineStart, fragment = "seen 192.", "168.1.15"
	rest := " joined " + strings.Repeat("z", outputTailLimit-len(fragment)-len(" joined "))
	writeSubprocessOutput(t, writer, lineStart+fragment+rest)
	assertLongProxyOutputTail(t, r, rest)
}

func TestOutputTailWithoutANewlineOrATokenBoundaryInTheWindowIsEmpty(t *testing.T) {
	r, _ := newRecordingReporter(t, testSettings())
	defer r.Close()
	writer := r.LineWriter(t.Context(), "proxy")
	writeSubprocessOutput(t, writer, "seen a")
	writeSubprocessOutput(t, writer, strings.Repeat("a", outputTailLimit))
	assertLongProxyOutputTail(t, r, "")
}

func TestOutputTailAfterOptInStartsOnTheFirstWholeLineWhenTheOptOutCutALine(t *testing.T) {
	r := newReporterWithSavedTelemetry(t, testSettings())
	writer := r.LineWriter(t.Context(), "proxy")
	writeSubprocessOutput(t, writer, "before the opt-out\n")
	logsOff := testSettings()
	logsOff.Logs = false
	saveTelemetryForReporter(t, r, logsOff)
	writeSubprocessOutput(t, writer, "join from 192.")
	saveTelemetryForReporter(t, r, testSettings())
	writeSubprocessOutput(t, writer, "168.1.15 resumed\nafter the opt-in\n")
	assertProxyOutputTail(t, r, "after the opt-in\n")
}

func TestOutputTailWithoutACutKeepsItsLeadingRun(t *testing.T) {
	for name, output := range map[string]string{
		"date and time":         "2026-12-20 01:02:03 joined\n",
		"address-shaped run":    "168.1.15 joined\n",
		"RFC 3339 timestamp":    "2026-12-20T01:02:03Z joined\n",
		"journal short-iso run": "2026-12-20T01:02:03.123456+0100 joined\n",
	} {
		t.Run(name, func(t *testing.T) {
			r, transport := newRecordingReporter(t, testSettings())
			writeSubprocessOutput(t, r.LineWriter(t.Context(), "proxy"), output)
			assertEqual(t, "output tail attachment", string(failureOutput(t, r, transport)), output)
		})
	}
}

func TestCutOutputTailReplacesALeadingAddressFragmentAndKeepsATimestamp(t *testing.T) {
	const cutLine = "seen 192.168.1.15\n"
	for _, testCase := range []struct {
		name          string
		firstLine     string
		wantFirstLine string
	}{
		{"RFC 3339 timestamp", "2026-12-20T01:02:03Z joined\n", "2026-12-20T01:02:03Z joined\n"},
		{"date and time", "2026-12-20 01:02:03 joined\n", "2026-12-20 01:02:03 joined\n"},
		{"address fragment", "168.1.15 joined\n", "<address-fragment> joined\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			r, transport := newRecordingReporter(t, testSettings())
			writer := r.LineWriter(t.Context(), "proxy")
			const discardedBytes = len("seen 192.")
			filler := strings.Repeat("z", outputTailLimit-len(cutLine)-len(testCase.firstLine)+discardedBytes-1) + "\n"
			writeSubprocessOutput(t, writer, cutLine+testCase.firstLine)
			writeSubprocessOutput(t, writer, filler)
			if attachment := string(failureOutput(t, r, transport)); attachment != testCase.wantFirstLine+filler {
				t.Fatalf("cut output tail attachment starts with %q, want %q", attachment[:len(testCase.wantFirstLine)], testCase.wantFirstLine)
			}
		})
	}
}
