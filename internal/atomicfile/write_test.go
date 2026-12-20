package atomicfile

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/kjanat/udm-iptv/internal/filemode"
)

var errInjectedFailure = errors.New("injected failure")

const restrictiveUmask = 0o077

func useRestrictiveUmask(t *testing.T) {
	t.Helper()
	previous := syscall.Umask(restrictiveUmask)
	t.Cleanup(func() { syscall.Umask(previous) })
}

func permissionsOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	return info.Mode().Perm()
}

func requireContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s holds %q, want %q", path, got, want)
	}
}

func requireDirectoryEntries(t *testing.T, directory string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s holds %q, want %q", directory, got, want)
	}
}

func writeFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	observedOpenDirectory, observedCreateTemporaryFile := openDirectory, createTemporaryFile
	openDirectory, createTemporaryFile = openDirectoryOnDisk, createTemporaryFileOnDisk
	defer func() { openDirectory, createTemporaryFile = observedOpenDirectory, observedCreateTemporaryFile }()
	if err := Write(path, data, filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
}

type replacement struct {
	name    string
	replace func(t *testing.T, path string, data []byte) error
	mode    os.FileMode
}

func replacements() []replacement {
	return []replacement{
		{
			name: "Write",
			replace: func(_ *testing.T, path string, data []byte) error {
				return Write(path, data, filemode.SharedFile)
			},
			mode: filemode.SharedFile,
		},
		{
			name: "Copy",
			replace: func(t *testing.T, path string, data []byte) error {
				t.Helper()
				source := filepath.Join(t.TempDir(), "source")
				writeFixture(t, source, data)

				return Copy(source, path)
			},
			mode: filemode.Executable,
		},
		{
			name: "WriteFromReader",
			replace: func(_ *testing.T, path string, data []byte) error {
				return WriteFromReader(path, bytes.NewReader(data), filemode.PrivateExecutable)
			},
			mode: filemode.PrivateExecutable,
		},
	}
}

func TestWriteSetsTheRequestedModeUnderARestrictiveUmask(t *testing.T) {
	useRestrictiveUmask(t)
	for _, mode := range []os.FileMode{filemode.PrivateFile, filemode.SharedFile, filemode.PrivateExecutable, filemode.Executable} {
		path := filepath.Join(t.TempDir(), "file")
		if err := Write(path, []byte("data"), mode); err != nil {
			t.Fatal(err)
		}
		if got := permissionsOf(t, path); got != mode {
			t.Fatalf("Write(%v) created mode %v", mode, got)
		}
		requireContent(t, path, []byte("data"))
	}
}

func TestWriteSetsTheRequestedModeWhenReplacingAFileWithAnotherMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := Write(path, []byte("old"), filemode.Executable); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, []byte("new"), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	if got := permissionsOf(t, path); got != filemode.PrivateFile {
		t.Fatalf("replaced file has mode %v, want %v", got, os.FileMode(filemode.PrivateFile))
	}
	requireContent(t, path, []byte("new"))
}

func TestCopyInstallsAnExecutableCopyOfAPrivateSourceUnderARestrictiveUmask(t *testing.T) {
	useRestrictiveUmask(t)
	directory := t.TempDir()
	source := filepath.Join(directory, "source")
	writeFixture(t, source, []byte("#!/bin/sh\n"))
	target := filepath.Join(directory, "target")
	if err := Copy(source, target); err != nil {
		t.Fatal(err)
	}
	if got := permissionsOf(t, target); got != filemode.Executable {
		t.Fatalf("Copy created mode %v, want %v", got, os.FileMode(filemode.Executable))
	}
	if got := permissionsOf(t, source); got != filemode.PrivateFile {
		t.Fatalf("Copy changed the source mode to %v", got)
	}
	requireContent(t, target, []byte("#!/bin/sh\n"))
}

func TestReplacementCreatesMissingParentDirectoriesAsSharedDirectoriesUnderARestrictiveUmask(t *testing.T) {
	for _, operation := range replacements() {
		t.Run(operation.name, func(t *testing.T) {
			useRestrictiveUmask(t)
			root := t.TempDir()
			path := filepath.Join(root, "first", "second", "file")
			if err := operation.replace(t, path, []byte("data")); err != nil {
				t.Fatal(err)
			}
			for _, directory := range []string{filepath.Join(root, "first"), filepath.Join(root, "first", "second")} {
				if got := permissionsOf(t, directory); got != filemode.SharedDir {
					t.Fatalf("%s has mode %v, want %v", directory, got, os.FileMode(filemode.SharedDir))
				}
			}
			if got := permissionsOf(t, path); got != operation.mode {
				t.Fatalf("%s has mode %v, want %v", path, got, operation.mode)
			}
			requireContent(t, path, []byte("data"))
		})
	}
}

func TestWriteLeavesTheModeOfAPresentParentDirectoryAlone(t *testing.T) {
	root := t.TempDir()
	present := filepath.Join(root, "present")
	if err := os.Mkdir(present, filemode.PrivateDir); err != nil {
		t.Fatal(err)
	}
	if err := Write(filepath.Join(present, "created", "file"), []byte("data"), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	if got := permissionsOf(t, present); got != filemode.PrivateDir {
		t.Fatalf("%s has mode %v, want %v", present, got, os.FileMode(filemode.PrivateDir))
	}
	if got := permissionsOf(t, filepath.Join(present, "created")); got != filemode.SharedDir {
		t.Fatalf("created directory has mode %v, want %v", got, os.FileMode(filemode.SharedDir))
	}
}

func TestWriteReportsAParentPathThroughARegularFile(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	writeFixture(t, blocker, []byte("file"))
	err := Write(filepath.Join(blocker, "child", "file"), []byte("data"), filemode.PrivateFile)
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Write through a regular file returned %v, want ENOTDIR", err)
	}
	requireDirectoryEntries(t, root, "blocker")
}

func readWholeVersionsUntilStopped(path string, versions [][]byte, stop <-chan struct{}) bool {
	for {
		select {
		case <-stop:
			return true
		default:
		}
		data, err := os.ReadFile(path)
		if err != nil || !slices.ContainsFunc(versions, func(version []byte) bool { return bytes.Equal(data, version) }) {
			return false
		}
	}
}

func TestReplacementSwapsTheWholeFileForConcurrentReaders(t *testing.T) {
	const size = 256 << 10
	const rounds = 20
	for _, operation := range replacements() {
		t.Run(operation.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "file")
			versions := [][]byte{bytes.Repeat([]byte{'a'}, size), bytes.Repeat([]byte{'b'}, size)}
			writeFixture(t, path, versions[0])
			stop := make(chan struct{})
			var readers sync.WaitGroup
			var readerSawAWholeVersionOnly bool
			readers.Go(func() { readerSawAWholeVersionOnly = readWholeVersionsUntilStopped(path, versions, stop) })
			for round := range rounds {
				if err := operation.replace(t, path, versions[(round+1)%2]); err != nil {
					t.Fatal(err)
				}
			}
			close(stop)
			readers.Wait()
			if !readerSawAWholeVersionOnly {
				t.Fatal("reader saw a partial or missing file")
			}
			requireContent(t, path, versions[rounds%2])
		})
	}
}

func TestWriteLeavesAnOpenReaderOfTheReplacedFileOnTheOldContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	writeFixture(t, path, []byte("old"))
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeIgnoringError(reader)
	if err := Write(path, []byte("new content"), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, len("new content"))
	read, err := reader.Read(buffer)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(buffer[:read]); got != "old" {
		t.Fatalf("open reader saw %q, want old", got)
	}
	requireContent(t, path, []byte("new content"))
}

func TestWriteReplacesASymlinkWithARegularFileAndLeavesTheLinkTargetIntact(t *testing.T) {
	directory := t.TempDir()
	linkTarget := filepath.Join(directory, "link-target")
	writeFixture(t, linkTarget, []byte("target"))
	link := filepath.Join(directory, "link")
	if err := os.Symlink(linkTarget, link); err != nil {
		t.Fatal(err)
	}
	if err := Write(link, []byte("replacement"), filemode.SharedFile); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("%s has type %v after Write, want a regular file", link, info.Mode().Type())
	}
	requireContent(t, link, []byte("replacement"))
	requireContent(t, linkTarget, []byte("target"))
}

func TestReplacementRenamesATemporaryFileFromTheTargetDirectoryAndRemovesItWhenRenameFails(t *testing.T) {
	for _, operation := range replacements() {
		t.Run(operation.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "occupied")
			writeFixture(t, filepath.Join(path, "child"), []byte("child"))
			err := operation.replace(t, path, []byte("data"))
			var linkError *os.LinkError
			if !errors.As(err, &linkError) {
				t.Fatalf("replacing a non-empty directory returned %v, want a rename error", err)
			}
			if filepath.Dir(linkError.Old) != directory || !strings.HasPrefix(filepath.Base(linkError.Old), ".udm-iptv-") {
				t.Fatalf("temporary file %s sits outside %s", linkError.Old, directory)
			}
			if _, err := os.Lstat(linkError.Old); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("temporary file %s outlived the failed rename: %v", linkError.Old, err)
			}
			requireDirectoryEntries(t, directory, "occupied")
			requireContent(t, filepath.Join(path, "child"), []byte("child"))
		})
	}
}

func wrapped(operation string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}

	return nil
}

type faultyTemporaryFile struct {
	temporaryFile

	failing string
}

func (file faultyTemporaryFile) Chmod(mode os.FileMode) error {
	if file.failing == "chmod" {
		return errInjectedFailure
	}

	return wrapped("chmod", file.temporaryFile.Chmod(mode))
}

func (file faultyTemporaryFile) Write(data []byte) (int, error) {
	if file.failing == "write" {
		return 0, errInjectedFailure
	}

	written, err := file.temporaryFile.Write(data)

	return written, wrapped("write", err)
}

func (file faultyTemporaryFile) Sync() error {
	if file.failing == "sync" {
		return errInjectedFailure
	}

	return wrapped("sync", file.temporaryFile.Sync())
}

func (file faultyTemporaryFile) Close() error {
	err := file.temporaryFile.Close()
	if file.failing == "close" {
		return errInjectedFailure
	}

	return wrapped("close", err)
}

func useCreateTemporaryFile(t *testing.T, create func(directory string) (temporaryFile, error)) {
	t.Helper()
	previous := createTemporaryFile
	createTemporaryFile = create
	t.Cleanup(func() { createTemporaryFile = previous })
}

func TestReplacementFailureBeforeRenameLeavesTheTargetAndNoTemporaryFile(t *testing.T) {
	for _, operation := range replacements() {
		for _, failing := range []string{"chmod", "write", "sync", "close"} {
			t.Run(operation.name+"/"+failing, func(t *testing.T) {
				directory := t.TempDir()
				path := filepath.Join(directory, "file")
				writeFixture(t, path, []byte("old"))
				useCreateTemporaryFile(t, func(directory string) (temporaryFile, error) {
					file, err := createTemporaryFileOnDisk(directory)
					if err != nil {
						return nil, err
					}

					return faultyTemporaryFile{temporaryFile: file, failing: failing}, nil
				})
				if err := operation.replace(t, path, []byte("new")); !errors.Is(err, errInjectedFailure) {
					t.Fatalf("failing %s returned %v, want the injected failure", failing, err)
				}
				requireDirectoryEntries(t, directory, "file")
				requireContent(t, path, []byte("old"))
			})
		}
	}
}

func TestReplacementReportsATemporaryFileCreationFailure(t *testing.T) {
	for _, operation := range replacements() {
		t.Run(operation.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "file")
			writeFixture(t, path, []byte("old"))
			useCreateTemporaryFile(t, func(string) (temporaryFile, error) { return nil, errInjectedFailure })
			if err := operation.replace(t, path, []byte("new")); !errors.Is(err, errInjectedFailure) {
				t.Fatalf("replacement returned %v, want the injected failure", err)
			}
			requireDirectoryEntries(t, directory, "file")
			requireContent(t, path, []byte("old"))
		})
	}
}

func TestCreateTemporaryFileOnDiskReportsAMissingDirectory(t *testing.T) {
	file, err := createTemporaryFileOnDisk(filepath.Join(t.TempDir(), "missing"))
	if !errors.Is(err, fs.ErrNotExist) || file != nil {
		t.Fatalf("createTemporaryFileOnDisk returned %v, %v, want no file and ErrNotExist", file, err)
	}
}

func TestOpenDirectoryOnDiskReportsAPathThatIsNoDirectory(t *testing.T) {
	directory := t.TempDir()
	file := filepath.Join(directory, "file")
	writeFixture(t, file, []byte("data"))
	for path, want := range map[string]error{
		filepath.Join(directory, "missing"): fs.ErrNotExist,
		file:                                syscall.ENOTDIR,
	} {
		handle, err := openDirectoryOnDisk(path)
		if !errors.Is(err, want) || handle != nil {
			t.Fatalf("openDirectoryOnDisk(%s) returned %v, %v, want no handle and %v", path, handle, err, want)
		}
	}
}

type directoryEvent struct {
	operation string
	path      string
	target    string
}

type observedDirectory struct {
	directoryHandle

	path     string
	observer *directoryObserver
}

type directoryObserver struct {
	target  string
	events  []directoryEvent
	failing directoryEvent
}

func (observer *directoryObserver) observe(operation, path string) error {
	event := directoryEvent{operation: operation, path: path}
	if data, err := os.ReadFile(observer.target); err == nil {
		event.target = string(data)
	}
	observer.events = append(observer.events, event)
	if observer.failing.operation == operation && observer.failing.path == path {
		return errInjectedFailure
	}

	return nil
}

func (directory observedDirectory) Chmod(mode os.FileMode) error {
	if err := directory.observer.observe("chmod", directory.path); err != nil {
		return err
	}

	return wrapped("chmod", directory.directoryHandle.Chmod(mode))
}

func (directory observedDirectory) Sync() error {
	if err := directory.observer.observe("sync", directory.path); err != nil {
		return err
	}

	return wrapped("sync", directory.directoryHandle.Sync())
}

func (directory observedDirectory) Close() error {
	err := directory.directoryHandle.Close()
	if observed := directory.observer.observe("close", directory.path); observed != nil {
		return observed
	}

	return wrapped("close", err)
}

func observeDirectories(t *testing.T, target string, failing directoryEvent) *directoryObserver {
	t.Helper()
	observer := &directoryObserver{target: target, failing: failing}
	previous := openDirectory
	openDirectory = func(path string) (directoryHandle, error) {
		if err := observer.observe("open", path); err != nil {
			return nil, err
		}
		handle, err := openDirectoryOnDisk(path)
		if err != nil {
			return nil, err
		}

		return observedDirectory{directoryHandle: handle, path: path, observer: observer}, nil
	}
	t.Cleanup(func() { openDirectory = previous })

	return observer
}

func TestReplacementSyncsTheParentDirectoryAfterTheRename(t *testing.T) {
	for _, operation := range replacements() {
		t.Run(operation.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "file")
			writeFixture(t, path, []byte("old"))
			observer := observeDirectories(t, path, directoryEvent{})
			if err := operation.replace(t, path, []byte("new")); err != nil {
				t.Fatal(err)
			}
			want := []directoryEvent{
				{operation: "open", path: directory, target: "new"},
				{operation: "sync", path: directory, target: "new"},
				{operation: "close", path: directory, target: "new"},
			}
			if !slices.Equal(observer.events, want) {
				t.Fatalf("directory events %+v, want %+v", observer.events, want)
			}
		})
	}
}

func TestWriteSetsTheModeOfEachCreatedDirectoryAndSyncsItsParent(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first")
	second := filepath.Join(first, "second")
	path := filepath.Join(second, "file")
	observer := observeDirectories(t, path, directoryEvent{})
	if err := Write(path, []byte("new"), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	want := []directoryEvent{
		{operation: "open", path: first},
		{operation: "chmod", path: first},
		{operation: "close", path: first},
		{operation: "open", path: root},
		{operation: "sync", path: root},
		{operation: "close", path: root},
		{operation: "open", path: second},
		{operation: "chmod", path: second},
		{operation: "close", path: second},
		{operation: "open", path: first},
		{operation: "sync", path: first},
		{operation: "close", path: first},
		{operation: "open", path: second, target: "new"},
		{operation: "sync", path: second, target: "new"},
		{operation: "close", path: second, target: "new"},
	}
	if !slices.Equal(observer.events, want) {
		t.Fatalf("directory events %+v, want %+v", observer.events, want)
	}
}

func TestReplacementReportsAParentDirectoryFailureAfterTheRename(t *testing.T) {
	for _, operation := range replacements() {
		for _, failing := range []string{"open", "sync", "close"} {
			t.Run(operation.name+"/"+failing, func(t *testing.T) {
				directory := t.TempDir()
				path := filepath.Join(directory, "file")
				writeFixture(t, path, []byte("old"))
				observeDirectories(t, path, directoryEvent{operation: failing, path: directory})
				if err := operation.replace(t, path, []byte("new")); !errors.Is(err, errInjectedFailure) {
					t.Fatalf("failing directory %s returned %v, want the injected failure", failing, err)
				}
				requireDirectoryEntries(t, directory, "file")
				requireContent(t, path, []byte("new"))
			})
		}
	}
}

func TestWriteReportsACreatedDirectoryFailure(t *testing.T) {
	cases := []struct {
		name      string
		operation string
		inCreated bool
	}{
		{name: "created/open", operation: "open", inCreated: true},
		{name: "created/chmod", operation: "chmod", inCreated: true},
		{name: "created/close", operation: "close", inCreated: true},
		{name: "parent/open", operation: "open"},
		{name: "parent/sync", operation: "sync"},
		{name: "parent/close", operation: "close"},
	}
	for _, failure := range cases {
		t.Run(failure.name, func(t *testing.T) {
			root := t.TempDir()
			created := filepath.Join(root, "created")
			path := filepath.Join(created, "file")
			failing := directoryEvent{operation: failure.operation, path: root}
			if failure.inCreated {
				failing.path = created
			}
			observeDirectories(t, path, failing)
			if err := Write(path, []byte("new"), filemode.PrivateFile); !errors.Is(err, errInjectedFailure) {
				t.Fatalf("failing %s of %s returned %v, want the injected failure", failing.operation, failing.path, err)
			}
			if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s exists after a failed directory step: %v", path, err)
			}
		})
	}
}

func TestCopyReportsAMissingSource(t *testing.T) {
	directory := t.TempDir()
	err := Copy(filepath.Join(directory, "missing"), filepath.Join(directory, "target"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Copy of a missing source returned %v, want ErrNotExist", err)
	}
	requireDirectoryEntries(t, directory)
}

func TestCopyOfAnUnreadableSourceLeavesTheTargetAndNoTemporaryFile(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	writeFixture(t, target, []byte("old"))
	source := filepath.Join(directory, "source")
	if err := os.Mkdir(source, filemode.PrivateDir); err != nil {
		t.Fatal(err)
	}
	if err := Copy(source, target); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("Copy of a directory returned %v, want EISDIR", err)
	}
	requireDirectoryEntries(t, directory, "source", "target")
	requireContent(t, target, []byte("old"))
}

type readerFailingAfterPartialContent struct {
	partialContent []byte
	consumed       bool
}

func (reader *readerFailingAfterPartialContent) Read(buffer []byte) (int, error) {
	if reader.consumed {
		return 0, errInjectedFailure
	}
	reader.consumed = true

	return copy(buffer, reader.partialContent), nil
}

func TestWriteFromReaderFailingSourceLeavesTheTargetAndNoTemporaryFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "file")
	writeFixture(t, path, []byte("old"))
	source := &readerFailingAfterPartialContent{partialContent: []byte("partial")}
	if err := WriteFromReader(path, source, filemode.PrivateFile); !errors.Is(err, errInjectedFailure) {
		t.Fatalf("WriteFromReader with a failing source returned %v, want the injected failure", err)
	}
	requireDirectoryEntries(t, directory, "file")
	requireContent(t, path, []byte("old"))
}

func TestSyncDirectoryOpensSyncsAndClosesTheDirectory(t *testing.T) {
	directory := t.TempDir()
	observer := observeDirectories(t, filepath.Join(directory, "unused"), directoryEvent{})
	if err := SyncDirectory(directory); err != nil {
		t.Fatal(err)
	}
	want := []directoryEvent{
		{operation: "open", path: directory},
		{operation: "sync", path: directory},
		{operation: "close", path: directory},
	}
	if !slices.Equal(observer.events, want) {
		t.Fatalf("directory events %+v, want %+v", observer.events, want)
	}
}

func TestSyncDirectoryReportsEachDirectoryFailure(t *testing.T) {
	for _, failing := range []string{"open", "sync", "close"} {
		t.Run(failing, func(t *testing.T) {
			directory := t.TempDir()
			observeDirectories(t, filepath.Join(directory, "unused"), directoryEvent{operation: failing, path: directory})
			if err := SyncDirectory(directory); !errors.Is(err, errInjectedFailure) {
				t.Fatalf("failing directory %s returned %v, want the injected failure", failing, err)
			}
		})
	}
}

func TestSyncDirectoryReportsAMissingDirectory(t *testing.T) {
	if err := SyncDirectory(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SyncDirectory of a missing directory returned %v, want ErrNotExist", err)
	}
}
