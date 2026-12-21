package installer

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

type packageScriptSyncFailure string

const (
	packageScriptSyncSucceeds            packageScriptSyncFailure = ""
	packageScriptSyncFailsOnTheFile      packageScriptSyncFailure = "file"
	packageScriptSyncFailsOnTheDirectory packageScriptSyncFailure = "directory"
)

const (
	packageScriptSyncStubDirectoryName         = "package-script-sync-stub"
	packageScriptSyncedPathsLogName            = "package-script-synced-paths"
	packageScriptSyncedPathKindFile            = "file"
	packageScriptSyncedPathKindDirectory       = "directory"
	packageScriptSyncedPathFieldSeparator      = "\t"
	packageScriptSyncedDirectoryEntrySeparator = "/"
)

const packageScriptSyncStub = `#!/bin/sh
set -eu
if [ "${1:-}" != -- ]; then
	printf 'unexpected arguments\t%s\t\n' "$*" >> "${TEST_SYNC_LOG}"
	exit 2
fi
shift
kind=none
for target in "$@"; do
	if [ -d "${target}" ]; then
		kind=directory
		entries=$(ls -A "${target}" | tr '\n' /)
		printf 'directory\t%s\t%s\n' "${target}" "${entries}" >> "${TEST_SYNC_LOG}"
	elif [ -f "${target}" ]; then
		kind=file
		printf 'file\t%s\t\n' "${target}" >> "${TEST_SYNC_LOG}"
	else
		printf 'missing\t%s\t\n' "${target}" >> "${TEST_SYNC_LOG}"
		exit 1
	fi
done
if [ "${kind}" = "${TEST_SYNC_FAIL:-}" ]; then
	exit 1
fi
`

type packageScriptSyncedPath struct {
	kind    string
	path    string
	entries []string
}

func installPackageScriptSyncStub(t *testing.T, directory string) {
	t.Helper()
	stubPath := filepath.Join(directory, packageScriptSyncStubDirectoryName, "sync")
	if err := atomicfile.Write(stubPath, []byte(packageScriptSyncStub), filemode.PrivateExecutable); err != nil {
		t.Fatal(err)
	}
}

func packageScriptSyncStubEnvironment(directory string, failure packageScriptSyncFailure) []string {
	return []string{
		"PATH=" + filepath.Join(directory, packageScriptSyncStubDirectoryName) + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TEST_SYNC_LOG=" + filepath.Join(directory, packageScriptSyncedPathsLogName),
		"TEST_SYNC_FAIL=" + string(failure),
	}
}

func readPackageScriptSyncedPaths(t *testing.T, directory string) []packageScriptSyncedPath {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(directory, packageScriptSyncedPathsLogName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var synced []packageScriptSyncedPath
	for line := range strings.Lines(string(log)) {
		fields := strings.Split(strings.TrimSuffix(line, "\n"), packageScriptSyncedPathFieldSeparator)
		if len(fields) != 3 {
			t.Fatalf("sync stub log line %q has %d fields, want 3", line, len(fields))
		}
		entries := strings.Split(strings.TrimSuffix(fields[2], packageScriptSyncedDirectoryEntrySeparator), packageScriptSyncedDirectoryEntrySeparator)
		if fields[2] == "" {
			entries = nil
		}
		synced = append(synced, packageScriptSyncedPath{kind: fields[0], path: fields[1], entries: entries})
	}

	return synced
}

func assertPackageScriptSyncedNothing(t *testing.T, directory string) {
	t.Helper()
	if synced := readPackageScriptSyncedPaths(t, directory); len(synced) != 0 {
		t.Fatalf("package script synced %+v, want no sync", synced)
	}
}

func assertPackageScriptSyncedTheFileBeforeTheRename(t *testing.T, synced packageScriptSyncedPath, temporaryNamePrefix, destination string) {
	t.Helper()
	if synced.kind != packageScriptSyncedPathKindFile ||
		filepath.Dir(synced.path) != filepath.Dir(destination) ||
		!strings.HasPrefix(filepath.Base(synced.path), temporaryNamePrefix) ||
		synced.path == destination {
		t.Fatalf("package script synced %+v before the rename, want the file %s* that becomes %s", synced, filepath.Join(filepath.Dir(destination), temporaryNamePrefix), destination)
	}
}

func assertPackageScriptSyncedTheDirectoryAfterTheRename(t *testing.T, synced, renamedFile packageScriptSyncedPath, destination string) {
	t.Helper()
	assertPackageScriptSyncedTheDirectoryHoldingTheEntry(t, synced, filepath.Dir(destination), filepath.Base(destination), filepath.Base(renamedFile.path))
}

func assertPackageScriptSyncedTheDirectoryHoldingTheEntry(t *testing.T, synced packageScriptSyncedPath, directory, wantedEntry string, unwantedEntries ...string) {
	t.Helper()
	if synced.kind != packageScriptSyncedPathKindDirectory || synced.path != directory {
		t.Fatalf("package script synced %+v, want the directory %s", synced, directory)
	}
	if !slices.Contains(synced.entries, wantedEntry) {
		t.Fatalf("directory %s held %q at its sync, want %s", directory, synced.entries, wantedEntry)
	}
	for _, unwantedEntry := range unwantedEntries {
		if slices.Contains(synced.entries, unwantedEntry) {
			t.Fatalf("directory %s held %q at its sync, want %s renamed away", directory, synced.entries, unwantedEntry)
		}
	}
}

func assertPackageScriptSyncedTheRenameDurably(t *testing.T, directory, temporaryNamePrefix, destination string) {
	t.Helper()
	synced := readPackageScriptSyncedPaths(t, directory)
	if len(synced) != 2 {
		t.Fatalf("package script synced %+v, want the renamed file and then its directory", synced)
	}
	assertPackageScriptSyncedTheFileBeforeTheRename(t, synced[0], temporaryNamePrefix, destination)
	assertPackageScriptSyncedTheDirectoryAfterTheRename(t, synced[1], synced[0], destination)
}

func assertPackageScriptSyncedPathKinds(t *testing.T, directory string, want []string) {
	t.Helper()
	synced := readPackageScriptSyncedPaths(t, directory)
	kinds := make([]string, 0, len(synced))
	for _, path := range synced {
		kinds = append(kinds, path.kind)
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("package script synced %+v, want kinds %q", synced, want)
	}
}
