package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
)

func TestMajorVersionQuestionStatesBothVersionsAndTheReportingDefault(t *testing.T) {
	t.Parallel()
	for answer, want := range map[string]bool{
		"y\n":    true,
		"YES\n":  true,
		"yes":    true,
		"n\n":    false,
		"\n":     false,
		"":       false,
		"sure\n": false,
	} {
		var terminal bytes.Buffer
		application := &Application{In: strings.NewReader(answer), Err: &terminal}
		confirmed, err := application.confirmMajorVersionChange(t.Context(), "5.4.0", "6.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if confirmed != want {
			t.Fatalf("answer %q confirmed = %t", answer, confirmed)
		}
		wantQuestion := "This upgrade moves udm-iptv from 5.4.0 to 6.0.0, a major version change.\n" +
			"Remote reporting stays off until you answer the reporting question in `udm-iptv configure`, and a saved answer carries over.\n" +
			"Continue? [y/N] "
		if terminal.String() != wantQuestion {
			t.Fatalf("question = %q", terminal.String())
		}
	}
}

func TestMajorVersionQuestionReturnsReadAndWriteFailures(t *testing.T) {
	t.Parallel()
	unreadable := &Application{In: iotest.ErrReader(errPrivateFailure), Err: &bytes.Buffer{}}
	if confirmed, err := unreadable.confirmMajorVersionChange(t.Context(), "5.4.0", "6.0.0"); confirmed || !errors.Is(err, errPrivateFailure) {
		t.Fatalf("unreadable answer: confirmed=%t err=%v", confirmed, err)
	}
	unwritable := &Application{In: strings.NewReader("y\n"), Err: failingWriter{failure: errPrivateFailure}}
	if confirmed, err := unwritable.confirmMajorVersionChange(t.Context(), "5.4.0", "6.0.0"); confirmed || !errors.Is(err, errPrivateFailure) {
		t.Fatalf("unwritable question: confirmed=%t err=%v", confirmed, err)
	}
}

type failingWriter struct{ failure error }

func (writer failingWriter) Write([]byte) (int, error) { return 0, writer.failure }

func TestUpgraderAsksTheMajorVersionQuestionOnlyOnATerminal(t *testing.T) {
	t.Parallel()
	answerPath := filepath.Join(t.TempDir(), "answer")
	if err := atomicfile.Write(answerPath, []byte("y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	regularFile, err := os.Open(answerPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeIgnoringError(regularFile) })
	closedFile, err := os.Open(answerPath)
	if err != nil {
		t.Fatal(err)
	}
	closeIgnoringError(closedFile)
	for name, application := range map[string]*Application{
		"piped text":   {In: strings.NewReader("y\n")},
		"regular file": {In: regularFile},
		"closed file":  {In: closedFile},
		"nil file":     {In: (*os.File)(nil)},
		"absent input": {},
	} {
		if application.upgrader().ConfirmMajorVersionChange != nil {
			t.Fatalf("%s is treated as a terminal", name)
		}
	}
	pseudoTerminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeIgnoringError(pseudoTerminal) })
	if (&Application{In: pseudoTerminal}).upgrader().ConfirmMajorVersionChange == nil {
		t.Fatal("a terminal on standard input gets no question")
	}
}

func TestUpgradeForceFlagUsageCoversAMajorUpgrade(t *testing.T) {
	t.Parallel()
	command := (&Application{}).upgradeCommand()
	if usage := command.Flags().Lookup("force").Usage; !strings.Contains(usage, "major upgrade") {
		t.Fatalf("--force usage = %q", usage)
	}
}
