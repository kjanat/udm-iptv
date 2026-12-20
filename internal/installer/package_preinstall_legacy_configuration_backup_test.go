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

const (
	packagePreinstallLegacyConfigurationBackupTemporaryNamePrefix = legacyConfigurationBackupName + "."
	packagePreinstallFailingCopyStubDirectoryName                 = "package-preinstall-failing-copy-stub"
	packagePreinstallLegacyConfigurationBackupSyncCount           = 3
)

const packagePreinstallFailingCopyStubWritingATruncatedLegacyConfiguration = `#!/bin/sh
printf 'IPTV_WAN_INTERFACE=eth' > "$2"
exit 1
`

type packagePreinstallLegacyConfigurationBackupCase struct {
	name                                   string
	legacyConfigurationIsMissing           bool
	savedJSONConfigurationIsPresent        bool
	stateDirectoryIsMissing                bool
	copyOfTheLegacyConfigurationFails      bool
	syncFailure                            packageScriptSyncFailure
	wantError                              bool
	wantLegacyConfigurationBackup          bool
	wantSyncedPathKindsInLog               []string
	wantLegacyConfigurationBackupSyncOrder bool
}

func TestPackagePreinstallBacksUpTheLegacyConfigurationDurably(t *testing.T) {
	t.Parallel()
	backupSyncKinds := []string{packageScriptSyncedPathKindFile, packageScriptSyncedPathKindDirectory, packageScriptSyncedPathKindDirectory}
	for _, test := range []packagePreinstallLegacyConfigurationBackupCase{
		{
			name:                                   "legacy configuration without a saved JSON configuration",
			wantLegacyConfigurationBackup:          true,
			wantSyncedPathKindsInLog:               backupSyncKinds,
			wantLegacyConfigurationBackupSyncOrder: true,
		},
		{
			name:                                   "legacy configuration with a missing state directory",
			stateDirectoryIsMissing:                true,
			wantLegacyConfigurationBackup:          true,
			wantSyncedPathKindsInLog:               backupSyncKinds,
			wantLegacyConfigurationBackupSyncOrder: true,
		},
		{name: "legacy configuration with a saved JSON configuration", savedJSONConfigurationIsPresent: true},
		{name: "no legacy configuration", legacyConfigurationIsMissing: true},
		{name: "the copy of the legacy configuration fails", copyOfTheLegacyConfigurationFails: true, wantError: true},
		{
			name:                     "the sync of the copied legacy configuration fails before the rename",
			syncFailure:              packageScriptSyncFailsOnTheFile,
			wantError:                true,
			wantSyncedPathKindsInLog: []string{packageScriptSyncedPathKindFile},
		},
		{
			name:                                   "the sync of the state directories fails after the rename",
			syncFailure:                            packageScriptSyncFailsOnTheDirectory,
			wantError:                              true,
			wantLegacyConfigurationBackup:          true,
			wantSyncedPathKindsInLog:               backupSyncKinds,
			wantLegacyConfigurationBackupSyncOrder: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runPackagePreinstallLegacyConfigurationBackupCase(t, test)
		})
	}
}

func runPackagePreinstallLegacyConfigurationBackupCase(t *testing.T, test packagePreinstallLegacyConfigurationBackupCase) {
	t.Helper()
	directory := preparePackageMigration(t, packageMigrationCase{
		noConfig:  test.legacyConfigurationIsMissing,
		savedJSON: test.savedJSONConfigurationIsPresent,
	})
	if test.stateDirectoryIsMissing {
		if err := os.Remove(filepath.Join(directory, "state")); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.CommandContext(t.Context(), "sh", "-c", packageMigrationScript(t, directory), "preinstall", "install")
	command.Env = append(os.Environ(), packageScriptSyncStubEnvironment(directory, test.syncFailure)...)
	if test.copyOfTheLegacyConfigurationFails {
		command.Env = append(command.Env, installPackagePreinstallFailingCopyStub(t, directory))
	}

	output, err := command.CombinedOutput()

	if (err != nil) != test.wantError {
		t.Fatalf("preinstall error = %v, want error %t\n%s", err, test.wantError, output)
	}
	assertPackagePreinstallLegacyConfigurationBackup(t, directory, test.wantLegacyConfigurationBackup)
	assertPackagePreinstallLeftNoTemporaryLegacyConfigurationBackup(t, directory)
	assertPackageScriptSyncedPathKinds(t, directory, test.wantSyncedPathKindsInLog)
	if test.wantLegacyConfigurationBackupSyncOrder {
		assertPackagePreinstallSyncedTheLegacyConfigurationBackupDurably(t, directory, readPackageScriptSyncedPaths(t, directory))
	}
	if test.savedJSONConfigurationIsPresent {
		assertMigrationJSONPreserved(t, directory)
	}
}

func installPackagePreinstallFailingCopyStub(t *testing.T, directory string) string {
	t.Helper()
	stubDirectory := filepath.Join(directory, packagePreinstallFailingCopyStubDirectoryName)
	if err := atomicfile.Write(filepath.Join(stubDirectory, "cp"), []byte(packagePreinstallFailingCopyStubWritingATruncatedLegacyConfiguration), filemode.PrivateExecutable); err != nil {
		t.Fatal(err)
	}

	return "PATH=" + stubDirectory + string(os.PathListSeparator) + filepath.Join(directory, packageScriptSyncStubDirectoryName) + string(os.PathListSeparator) + os.Getenv("PATH")
}

func assertPackagePreinstallLegacyConfigurationBackup(t *testing.T, directory string, wantBackup bool) {
	t.Helper()
	backupPath := filepath.Join(directory, "state", legacyConfigurationBackupName)
	backup, err := os.ReadFile(backupPath)
	if !wantBackup {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preinstall wrote a legacy configuration backup: %q, %v", backup, err)
		}
		return
	}
	if err != nil || string(backup) != packageMigrationLegacy {
		t.Fatalf("legacy configuration backup = %q, %v, want %q", backup, err, packageMigrationLegacy)
	}
	info, err := os.Stat(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != filemode.PrivateFile {
		t.Fatalf("legacy configuration backup mode = %v, want %v", info.Mode().Perm(), os.FileMode(filemode.PrivateFile))
	}
}

func assertPackagePreinstallLeftNoTemporaryLegacyConfigurationBackup(t *testing.T, directory string) {
	t.Helper()
	leftovers, err := filepath.Glob(filepath.Join(directory, "state", packagePreinstallLegacyConfigurationBackupTemporaryNamePrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("preinstall left temporary legacy configuration backups %q", leftovers)
	}
}

func assertPackagePreinstallSyncedTheLegacyConfigurationBackupDurably(t *testing.T, directory string, synced []packageScriptSyncedPath) {
	t.Helper()
	state := filepath.Join(directory, "state")
	backup := filepath.Join(state, legacyConfigurationBackupName)
	if len(synced) < packagePreinstallLegacyConfigurationBackupSyncCount {
		t.Fatalf("preinstall synced %+v, want the legacy configuration backup, the state directory and its parent", synced)
	}
	assertPackageScriptSyncedTheFileBeforeTheRename(t, synced[0], packagePreinstallLegacyConfigurationBackupTemporaryNamePrefix, backup)
	assertPackageScriptSyncedTheDirectoryAfterTheRename(t, synced[1], synced[0], backup)
	assertPackageScriptSyncedTheDirectoryHoldingTheEntry(t, synced[2], directory, filepath.Base(state))
}
