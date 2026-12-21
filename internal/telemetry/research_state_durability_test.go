package telemetry

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kjanat/udm-iptv/internal/filemode"
)

var errInjectedResearchStateReplacementFailure = errors.New("injected research state replacement failure")

type researchStateReplacement struct {
	path string
	data []byte
	mode os.FileMode
}

func observeResearchStateReplacements(t *testing.T, failure error) *[]researchStateReplacement {
	t.Helper()
	var replacements []researchStateReplacement
	previous := replaceTelemetryResearchStateFileAtomically
	replaceTelemetryResearchStateFileAtomically = func(path string, data []byte, mode os.FileMode) error {
		replacements = append(replacements, researchStateReplacement{path: path, data: data, mode: mode})
		if failure != nil {
			return failure
		}

		return previous(path, data, mode)
	}
	t.Cleanup(func() { replaceTelemetryResearchStateFileAtomically = previous })

	return &replacements
}

func TestResearchStateIsReplacedThroughTheDurableAtomicFileWrite(t *testing.T) {
	directory := t.TempDir()
	replacements := observeResearchStateReplacements(t, nil)
	if err := withResearchState(directory, func(state *researchState) error {
		state.Revision = 3

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "telemetry-research.json")
	if len(*replacements) != 1 {
		t.Fatalf("research state replacements %+v, want one replacement of %s", *replacements, path)
	}
	replacement := (*replacements)[0]
	if replacement.path != path || replacement.mode != filemode.PrivateFile {
		t.Fatalf("research state replaced %s with mode %v, want %s with mode %v", replacement.path, replacement.mode, path, os.FileMode(filemode.PrivateFile))
	}
	var written researchState
	if err := json.Unmarshal(replacement.data, &written); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadResearchState(path)
	if err != nil {
		t.Fatal(err)
	}
	if written.Revision != 3 || loaded.Revision != 3 || loaded.ID != written.ID {
		t.Fatalf("research state wrote %+v and loaded %+v, want revision 3 with one identity", written, loaded)
	}
}

func TestResearchStateReportsAFailedReplacement(t *testing.T) {
	directory := t.TempDir()
	observeResearchStateReplacements(t, errInjectedResearchStateReplacementFailure)
	err := withResearchState(directory, func(*researchState) error { return nil })
	if !errors.Is(err, errInjectedResearchStateReplacementFailure) {
		t.Fatalf("withResearchState returned %v, want the injected replacement failure", err)
	}
	if _, err := os.Lstat(filepath.Join(directory, "telemetry-research.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("research state exists after a failed replacement: %v", err)
	}
}
