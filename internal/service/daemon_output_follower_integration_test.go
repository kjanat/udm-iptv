//go:build linux && integration

package service

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"testing/iotest"
)

var errDaemonStdoutReadFixture = errors.New("daemon stdout pipe failed")

func TestDaemonOutputFollowerReportsAnUnreadableStdoutAsTheDaemonResult(t *testing.T) {
	for name, test := range map[string]struct {
		stdout io.Reader
		want   string
	}{
		"read error after the first line": {
			io.MultiReader(strings.NewReader(daemonAcquiring+"\n"), iotest.ErrReader(errDaemonStdoutReadFixture)),
			"daemon stdout unreadable: " + errDaemonStdoutReadFixture.Error(),
		},
		"line over the scanner limit before the result": {
			strings.NewReader(daemonAcquiring + "\n" + strings.Repeat("x", bufio.MaxScanTokenSize) + "\n" + daemonReturned + "<nil>\n"),
			"daemon stdout unreadable: " + bufio.ErrTooLong.Error(),
		},
		"readable stdout": {
			strings.NewReader(daemonAcquiring + "\n" + daemonReturned + "<nil>\n"),
			"<nil>",
		},
	} {
		t.Run(name, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), "true")
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			process := &daemonProcess{command: command, acquiring: make(chan struct{}), done: make(chan struct{}), stderr: new(bytes.Buffer)}
			process.follow(test.stdout)
			if process.result != test.want {
				t.Fatalf("daemon result = %q, want %q", process.result, test.want)
			}
		})
	}
}
