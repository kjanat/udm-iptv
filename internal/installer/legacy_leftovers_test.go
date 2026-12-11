package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
)

func recordingObsoleteUnitControl(state string, calls *[]string) func(context.Context) (obsoleteUnitControl, error) {
	record := func(call string) func(context.Context, string) error {
		return func(_ context.Context, unit string) error {
			*calls = append(*calls, call+" "+unit)
			return nil
		}
	}

	return func(context.Context) (obsoleteUnitControl, error) {
		return obsoleteUnitControl{
			activeState: func(context.Context, string) (string, error) { return state, nil },
			stop:        record("stop"),
			resetFailed: record("reset-failed"),
			reload: func(context.Context) error {
				*calls = append(*calls, "reload")
				return nil
			},
			disconnect: func() { *calls = append(*calls, "disconnect") },
		}, nil
	}
}

func TestRetireObsoleteRestoreUnitUnloadsEveryActiveState(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		state string
		want  []string
	}{
		{"active", []string{"stop udm-iptv-restore.service", "reload", "disconnect"}},
		{"failed", []string{"reset-failed udm-iptv-restore.service", "reload", "disconnect"}},
		{"inactive", []string{"reload", "disconnect"}},
	} {
		t.Run(test.state, func(t *testing.T) {
			t.Parallel()
			unitFile := filepath.Join(t.TempDir(), "udm-iptv-restore.service")
			if err := atomicfile.Write(unitFile, []byte("[Unit]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var calls []string
			if err := retireObsoleteRestoreUnit(t.Context(), unitFile, recordingObsoleteUnitControl(test.state, &calls)); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, test.want) {
				t.Fatalf("calls = %q; want %q", calls, test.want)
			}
			if _, err := os.Lstat(unitFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unit file survived: %v", err)
			}
		})
	}
}

func TestRetireObsoleteRestoreUnitSkipsSystemdWithoutUnitFile(t *testing.T) {
	t.Parallel()
	var calls []string
	unitFile := filepath.Join(t.TempDir(), "udm-iptv-restore.service")
	if err := retireObsoleteRestoreUnit(t.Context(), unitFile, recordingObsoleteUnitControl("active", &calls)); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
}

func TestMoveLegacyPackageConfigurationToBackupKeepsOneCopy(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	packageConfiguration := filepath.Join(directory, "udm-iptv.conf")
	backup := filepath.Join(directory, "state", "legacy.conf")
	if err := atomicfile.Write(packageConfiguration, []byte(packageMigrationLegacy), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := moveLegacyPackageConfigurationToBackup(packageConfiguration, backup); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(packageConfiguration); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("package configuration survived: %v", err)
		}
		data, err := os.ReadFile(backup)
		if err != nil || string(data) != packageMigrationLegacy {
			t.Fatalf("backup = %q, %v", data, err)
		}
	}
}

func TestReplaceSymlinkRepointsDanglingEnablementLink(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	unit := filepath.Join(directory, "etc", "udm-iptv.service")
	link := filepath.Join(directory, "wants", "udm-iptv.service")
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(directory, "lib", "udm-iptv.service"), link); err != nil {
		t.Fatal(err)
	}
	if err := replaceSymlink(unit, link); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(link); err != nil || target != unit {
		t.Fatalf("link = %q, %v", target, err)
	}
}
