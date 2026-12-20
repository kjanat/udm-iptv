package updater

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/installer"
)

const (
	unitOfTheInstalledRelease = "[Service]\nExecStart=old\n"
	unitOfTheNewRelease       = "[Service]\nExecStart=new\nKillMode=mixed\n"

	installStepSucceeds        = ""
	installStepFails           = "fail"
	installStepAwaitsTerminate = "await-termination"

	installStepFailureMessage = "the new service failed its health check, and the previous installation was restored"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "install" {
		os.Exit(runInstallStepOfTheFakeNewRelease(os.Args[1:]))
	}
	os.Exit(m.Run())
}

type fakeReleaseLayout struct {
	stateDir, configPath, unit, outcome, invocation, ready, terminated string
}

func fakeReleaseLayoutUnder(root string) fakeReleaseLayout {
	return fakeReleaseLayout{
		stateDir:   filepath.Join(root, "data", "udm-iptv"),
		configPath: filepath.Join(root, "data", "udm-iptv", "config.json"),
		unit:       filepath.Join(root, "etc", "systemd", "system", "udm-iptv.service"),
		outcome:    filepath.Join(root, "outcome"),
		invocation: filepath.Join(root, "invocation"),
		ready:      filepath.Join(root, "ready"),
		terminated: filepath.Join(root, "terminated"),
	}
}

func newFakeReleaseLayout(t *testing.T, outcome string) fakeReleaseLayout {
	t.Helper()
	layout := fakeReleaseLayoutUnder(t.TempDir())
	for path, contents := range map[string]string{
		installedTarget(layout.stateDir): "old executable",
		layout.unit:                      unitOfTheInstalledRelease,
		layout.outcome:                   outcome,
	} {
		if err := atomicfile.Write(path, []byte(contents), filemode.Executable); err != nil {
			t.Fatal(err)
		}
	}

	return layout
}

func runInstallStepOfTheFakeNewRelease(arguments []string) int {
	stateDir := os.Getenv("UDM_IPTV_STATE_DIR")
	layout := fakeReleaseLayoutUnder(filepath.Dir(filepath.Dir(stateDir)))
	release, err := installer.AcquireLock(stateDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	defer func() { _ = release() }()
	invocation := strings.Join(arguments, " ") + "\n" + os.Getenv("UDM_IPTV_CONFIG") + "\n"
	if err := atomicfile.Write(layout.invocation, []byte(invocation), filemode.PrivateFile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}
	outcome, err := os.ReadFile(layout.outcome)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}
	switch string(outcome) {
	case installStepFails:
		fmt.Fprintln(os.Stderr, installStepFailureMessage)
		return 1
	case installStepAwaitsTerminate:
		return awaitTermination(layout)
	}
	if err := atomicfile.Write(layout.unit, []byte(unitOfTheNewRelease), filemode.SharedFile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}

	return 0
}

func awaitTermination(layout fakeReleaseLayout) int {
	terminate := make(chan os.Signal, 1)
	signal.Notify(terminate, syscall.SIGTERM)
	if err := atomicfile.Write(layout.ready, nil, filemode.PrivateFile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}
	select {
	case <-terminate:
	case <-time.After(time.Minute):
		return 5
	}
	if err := atomicfile.Write(layout.terminated, nil, filemode.PrivateFile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}

	return 1
}

func fakeNewReleaseUpgrader(t *testing.T, layout fakeReleaseLayout, out, errOut io.Writer) Upgrader {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	return Upgrader{
		ConfigPath: layout.configPath, StateDir: layout.stateDir, Out: out, Err: errOut,
		fetch: func(context.Context, upgradeCandidate, string, string, string, string, os.FileMode) (string, error) {
			return executable, nil
		},
	}
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("%s holds %q, want %q: %v", path, data, want, err)
	}
}

func assertOperationLockFree(t *testing.T, stateDir string) {
	t.Helper()
	release, err := installer.AcquireLock(stateDir)
	if err != nil {
		t.Fatalf("the upgrade held the operation lock after it finished: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneUpgradeRunsTheInstallStepOfTheNewRelease(t *testing.T) {
	t.Parallel()
	layout := newFakeReleaseLayout(t, installStepSucceeds)
	var out bytes.Buffer
	upgrader := fakeNewReleaseUpgrader(t, layout, &out, io.Discard)
	if err := upgrader.applyStandaloneRelease(t.Context(), lockCandidate()); err != nil {
		t.Fatal(err)
	}
	assertContent(t, layout.unit, unitOfTheNewRelease)
	assertContent(t, layout.invocation, "install --force --non-interactive\n"+layout.configPath+"\n")
	assertOperationLockFree(t, layout.stateDir)
	if !strings.Contains(out.String(), "Downloading udm-iptv 5.0.1...") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestStandaloneUpgradeReportsAFailedInstallStep(t *testing.T) {
	t.Parallel()
	layout := newFakeReleaseLayout(t, installStepFails)
	var errOut bytes.Buffer
	upgrader := fakeNewReleaseUpgrader(t, layout, io.Discard, &errOut)
	err := upgrader.applyStandaloneRelease(t.Context(), lockCandidate())
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(err.Error(), "udm-iptv 5.0.1") {
		t.Fatalf("error: %v", err)
	}
	if !strings.Contains(errOut.String(), installStepFailureMessage) {
		t.Fatalf("the install step's report did not reach the user: %q", errOut.String())
	}
	assertContent(t, layout.unit, unitOfTheInstalledRelease)
	assertOperationLockFree(t, layout.stateDir)
}

func TestCancelledStandaloneUpgradeLetsTheInstallStepRollBack(t *testing.T) {
	t.Parallel()
	layout := newFakeReleaseLayout(t, installStepAwaitsTerminate)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(layout.ready); err == nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	upgrader := fakeNewReleaseUpgrader(t, layout, io.Discard, io.Discard)
	if err := upgrader.applyStandaloneRelease(ctx, lockCandidate()); err == nil {
		t.Fatal("a cancelled upgrade succeeded")
	}
	if _, err := os.Stat(layout.terminated); err != nil {
		t.Fatalf("the install step was killed before it could roll back: %v", err)
	}
}
