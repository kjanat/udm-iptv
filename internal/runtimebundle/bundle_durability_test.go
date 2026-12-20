package runtimebundle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/config"
)

var errInjectedDirectorySyncFailure = errors.New("injected directory sync failure")

type runtimeDirectorySyncObserver struct {
	runtimeDirectory string
	program          string
	events           []string
	failingEvent     int
}

func (observer *runtimeDirectorySyncObserver) describe(path string) string {
	if relative, err := filepath.Rel(observer.runtimeDirectory, path); err == nil && strings.HasPrefix(relative, ".bundle-") {
		_, staged, _ := strings.Cut(relative, string(filepath.Separator))

		return "staged generation directory " + filepath.Join(".", staged)
	}
	if path != observer.runtimeDirectory {
		return "unexpected directory " + path
	}
	generations := 0
	entries, _ := os.ReadDir(path)
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			generations++
		}
	}
	link, _ := os.Readlink(filepath.Join(path, observer.program))

	return fmt.Sprintf("runtime directory with %d generations and link %q", generations, link)
}

func observeRuntimeDirectorySyncs(t *testing.T, stateDir string, failingEvent int) *runtimeDirectorySyncObserver {
	t.Helper()
	observer := &runtimeDirectorySyncObserver{
		runtimeDirectory: filepath.Join(stateDir, "runtime"),
		program:          config.ProxyImproxy,
		failingEvent:     failingEvent,
	}
	previous := syncDirectoryEntriesToDisk
	syncDirectoryEntriesToDisk = func(path string) error {
		observer.events = append(observer.events, observer.describe(path))
		if len(observer.events) == observer.failingEvent {
			return errInjectedDirectorySyncFailure
		}

		return previous(path)
	}
	t.Cleanup(func() { syncDirectoryEntriesToDisk = previous })

	return observer
}

func dynamicallyLinkedProgram(t *testing.T) string {
	t.Helper()
	program, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}

	return program
}

func stagedDirectoriesOfGeneration(t *testing.T, generation string) []string {
	t.Helper()
	var directories []string
	if err := filepath.WalkDir(generation, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			relative, err := filepath.Rel(generation, path)
			if err != nil {
				return fmt.Errorf("relative path of %s: %w", path, err)
			}
			directories = append(directories, "staged generation directory "+relative)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(directories)

	return directories
}

func publishedGeneration(t *testing.T, stateDir string) string {
	t.Helper()
	link, err := os.Readlink(filepath.Join(stateDir, "runtime", config.ProxyImproxy))
	if err != nil {
		t.Fatal(err)
	}

	return link
}

func TestPreserveSyncsTheStagedGenerationBeforeItsRenameAndTheRuntimeDirectoryAfterEachRename(t *testing.T) {
	stateDir := t.TempDir()
	observer := observeRuntimeDirectorySyncs(t, stateDir, 0)
	if err := Preserve(stateDir, config.ProxyImproxy, dynamicallyLinkedProgram(t)); err != nil {
		t.Fatal(err)
	}
	generation := publishedGeneration(t, stateDir)
	staged := stagedDirectoriesOfGeneration(t, filepath.Join(stateDir, "runtime", generation))
	if !slices.Contains(staged, "staged generation directory lib") {
		t.Fatalf("generation %s holds directories %q, want a lib directory from a dynamically linked program", generation, staged)
	}
	want := slices.Concat(staged, []string{
		`runtime directory with 1 generations and link ""`,
		fmt.Sprintf("runtime directory with 1 generations and link %q", generation),
	})
	if !slices.Equal(observer.events, want) {
		t.Fatalf("directory syncs %q, want %q", observer.events, want)
	}
}

func TestPreserveOfAPresentGenerationSyncsOnlyTheRuntimeDirectoryAfterTheLinkRename(t *testing.T) {
	stateDir := t.TempDir()
	program := dynamicallyLinkedProgram(t)
	observeRuntimeDirectorySyncs(t, stateDir, 0)
	if err := Preserve(stateDir, config.ProxyImproxy, program); err != nil {
		t.Fatal(err)
	}
	observer := observeRuntimeDirectorySyncs(t, stateDir, 0)
	if err := Preserve(stateDir, config.ProxyImproxy, program); err != nil {
		t.Fatal(err)
	}
	want := []string{fmt.Sprintf("runtime directory with 1 generations and link %q", publishedGeneration(t, stateDir))}
	if !slices.Equal(observer.events, want) {
		t.Fatalf("directory syncs %q, want %q", observer.events, want)
	}
}

func runtimeDirectoryEntryNames(t *testing.T, runtimeDirectory string) []string {
	t.Helper()
	entries, err := os.ReadDir(runtimeDirectory)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

func runtimeEntriesAfterAFailedSync(events []string, failingEvent int, generation string) []string {
	switch {
	case strings.HasPrefix(events[failingEvent], "staged generation directory"):
		return []string{}
	case failingEvent == len(events)-1:
		return []string{generation, config.ProxyImproxy}
	default:
		return []string{generation}
	}
}

func TestPreserveReportsEachDirectorySyncFailure(t *testing.T) {
	stateDir := t.TempDir()
	program := dynamicallyLinkedProgram(t)
	successful := observeRuntimeDirectorySyncs(t, stateDir, 0)
	if err := Preserve(stateDir, config.ProxyImproxy, program); err != nil {
		t.Fatal(err)
	}
	events := slices.Clone(successful.events)
	if len(events) == 0 {
		t.Fatal("Preserve synced no directory")
	}
	generation := publishedGeneration(t, stateDir)
	for failingEvent, event := range events {
		t.Run(event, func(t *testing.T) {
			stateDir := t.TempDir()
			observeRuntimeDirectorySyncs(t, stateDir, failingEvent+1)
			if err := Preserve(stateDir, config.ProxyImproxy, program); !errors.Is(err, errInjectedDirectorySyncFailure) {
				t.Fatalf("Preserve returned %v, want the injected directory sync failure", err)
			}
			got := runtimeDirectoryEntryNames(t, filepath.Join(stateDir, "runtime"))
			if want := runtimeEntriesAfterAFailedSync(events, failingEvent, generation); !slices.Equal(got, want) {
				t.Fatalf("runtime directory holds %q after the failure, want %q", got, want)
			}
		})
	}
}
