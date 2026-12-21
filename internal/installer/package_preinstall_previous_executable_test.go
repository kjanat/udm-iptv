package installer

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

const packagePreinstallRunningExecutable = "#!/bin/sh\necho running v5\n"

type packagePreinstallInstalledExecutable int

const (
	packagePreinstallFindsARegularExecutable packagePreinstallInstalledExecutable = iota
	packagePreinstallFindsASymlinkedExecutable
	packagePreinstallFindsANonExecutableFile
	packagePreinstallFindsNoExecutable
)

type packagePreinstallPreviousExecutableCase struct {
	name                        string
	action                      string
	installedExecutable         packagePreinstallInstalledExecutable
	syncFailure                 packageScriptSyncFailure
	wantError                   bool
	wantSavedPreviousExecutable bool
	wantSyncedPathKindsInLog    []string
}

func TestPackagePreinstallSavesThePreviousExecutableDurablyBeforeAnUpgrade(t *testing.T) {
	t.Parallel()
	for _, test := range []packagePreinstallPreviousExecutableCase{
		{
			name:                        "upgrade over a regular executable",
			action:                      "upgrade",
			installedExecutable:         packagePreinstallFindsARegularExecutable,
			wantSavedPreviousExecutable: true,
			wantSyncedPathKindsInLog:    []string{packageScriptSyncedPathKindFile, packageScriptSyncedPathKindDirectory},
		},
		{name: "upgrade over a symlinked executable", action: "upgrade", installedExecutable: packagePreinstallFindsASymlinkedExecutable},
		{name: "upgrade over a non-executable file", action: "upgrade", installedExecutable: packagePreinstallFindsANonExecutableFile},
		{name: "upgrade without an executable", action: "upgrade", installedExecutable: packagePreinstallFindsNoExecutable},
		{name: "fresh installation over a regular executable", action: "install", installedExecutable: packagePreinstallFindsARegularExecutable},
		{
			name:                     "the sync of the copied executable fails before the rename",
			action:                   "upgrade",
			installedExecutable:      packagePreinstallFindsARegularExecutable,
			syncFailure:              packageScriptSyncFailsOnTheFile,
			wantError:                true,
			wantSyncedPathKindsInLog: []string{packageScriptSyncedPathKindFile},
		},
		{
			name:                        "the sync of the executable directory fails after the rename",
			action:                      "upgrade",
			installedExecutable:         packagePreinstallFindsARegularExecutable,
			syncFailure:                 packageScriptSyncFailsOnTheDirectory,
			wantError:                   true,
			wantSavedPreviousExecutable: true,
			wantSyncedPathKindsInLog:    []string{packageScriptSyncedPathKindFile, packageScriptSyncedPathKindDirectory},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			directory := preparePackageMigration(t, packageMigrationCase{goPackage: true, noConfig: true})
			executablePath := filepath.Join(directory, "state", "bin", "udm-iptv")
			previousExecutablePath := filepath.Join(directory, "state", "bin", ".udm-iptv.previous")
			installPackagePreinstallExecutable(t, executablePath, test.installedExecutable)
			command := exec.CommandContext(t.Context(), "sh", "-c", packageMigrationScript(t, directory), "preinstall", test.action, "5.0.0")
			command.Env = append(os.Environ(), packageScriptSyncStubEnvironment(directory, test.syncFailure)...)

			output, err := command.CombinedOutput()

			if (err != nil) != test.wantError {
				t.Fatalf("preinstall error = %v, want error %t\n%s", err, test.wantError, output)
			}
			assertPackagePreinstallPreviousExecutable(t, previousExecutablePath, test.wantSavedPreviousExecutable)
			assertPackageScriptSyncedPathKinds(t, directory, test.wantSyncedPathKindsInLog)
			if test.wantSavedPreviousExecutable {
				assertPackageScriptSyncedTheRenameDurably(t, directory, ".udm-iptv.previous-", previousExecutablePath)
			}
			assertPackagePreinstallLeftNoTemporaryPreviousExecutable(t, previousExecutablePath)
		})
	}
}

func installPackagePreinstallExecutable(t *testing.T, executablePath string, installed packagePreinstallInstalledExecutable) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(executablePath), filemode.SharedDir); err != nil {
		t.Fatal(err)
	}
	switch installed {
	case packagePreinstallFindsARegularExecutable:
		writePackagePreinstallRunningExecutable(t, executablePath, filemode.Executable)
	case packagePreinstallFindsASymlinkedExecutable:
		target := filepath.Join(filepath.Dir(executablePath), "udm-iptv-target")
		writePackagePreinstallRunningExecutable(t, target, filemode.Executable)
		if err := os.Symlink(target, executablePath); err != nil {
			t.Fatal(err)
		}
	case packagePreinstallFindsANonExecutableFile:
		writePackagePreinstallRunningExecutable(t, executablePath, filemode.SharedFile)
	case packagePreinstallFindsNoExecutable:
	default:
		t.Fatalf("unknown installed executable %d", installed)
	}
}

func writePackagePreinstallRunningExecutable(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := atomicfile.Write(path, []byte(packagePreinstallRunningExecutable), mode); err != nil {
		t.Fatal(err)
	}
}

func assertPackagePreinstallPreviousExecutable(t *testing.T, previousExecutablePath string, wantSaved bool) {
	t.Helper()
	previous, err := os.ReadFile(previousExecutablePath)
	if !wantSaved {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preinstall saved a previous executable: %q, %v", previous, err)
		}
		return
	}
	if err != nil || string(previous) != packagePreinstallRunningExecutable {
		t.Fatalf("previous executable = %q, %v, want %q", previous, err, packagePreinstallRunningExecutable)
	}
	info, err := os.Stat(previousExecutablePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != filemode.Executable {
		t.Fatalf("previous executable mode = %v, want %v", info.Mode().Perm(), os.FileMode(filemode.Executable))
	}
}

func assertPackagePreinstallLeftNoTemporaryPreviousExecutable(t *testing.T, previousExecutablePath string) {
	t.Helper()
	leftovers, err := filepath.Glob(previousExecutablePath + "-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("preinstall left temporary copies %q", leftovers)
	}
}
