package installer

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

const previousExecutableSavedByPreinst = "#!/bin/sh\necho older v5\n"

func TestPackagePostinstallRestoresThePreviousExecutableWhenTheNewExecutableRejectsTheSavedConfiguration(t *testing.T) {
	t.Parallel()
	for name, preinstSavedThePreviousExecutable := range map[string]bool{
		"the preinst saved the previous executable": true,
		"the preinst saved no previous executable":  false,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			command, directory := packageScriptCommand(t, "postinstall", "rejected", "kpn")
			executablePath := filepath.Join(directory, "bin", "udm-iptv")
			previousExecutablePath := filepath.Join(directory, "bin", ".udm-iptv.previous")
			wantedExecutable := packageBinaryStub
			if preinstSavedThePreviousExecutable {
				if err := atomicfile.Write(previousExecutablePath, []byte(previousExecutableSavedByPreinst), filemode.Executable); err != nil {
					t.Fatal(err)
				}
				wantedExecutable = previousExecutableSavedByPreinst
			}

			output, err := command.CombinedOutput()

			assertPostinstallRefusedTheRejectedConfiguration(t, string(output), err, preinstSavedThePreviousExecutable)
			executable, err := os.ReadFile(executablePath)
			if err != nil {
				t.Fatal(err)
			}
			if string(executable) != wantedExecutable {
				t.Fatalf("executable after postinstall = %q, want %q", executable, wantedExecutable)
			}
			assertPathsAbsent(t, previousExecutablePath)
			assertPostinstallStoppedAfterConfigureGet(t, directory)
		})
	}
}

func assertPostinstallRefusedTheRejectedConfiguration(t *testing.T, output string, err error, wantRestoredExecutable bool) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("postinstall error = %v, want exit status 1\n%s", err, output)
	}
	if !strings.Contains(output, "WAN interface must be a valid Linux interface name") {
		t.Fatalf("postinstall output names no rejected setting:\n%s", output)
	}
	if restored := strings.Contains(output, "restored the previous udm-iptv executable"); restored != wantRestoredExecutable {
		t.Fatalf("postinstall reports a restored executable: %t, want %t\n%s", restored, wantRestoredExecutable, output)
	}
}

func assertPostinstallStoppedAfterConfigureGet(t *testing.T, directory string) {
	t.Helper()
	calls, err := os.ReadFile(filepath.Join(directory, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	if calls, purged := strings.CutPrefix(string(calls), packageLegacyDebconfPurge); !purged || calls != "configure get\n" {
		t.Fatalf("postinstall calls = %q, want only configure get after the debconf purge", calls)
	}
}
