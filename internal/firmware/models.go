package firmware

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

type modelBoard struct{ Name, Board string }

// Existing image names remain canonical aliases; new boards use the catalog's
// lower-case platform identifier without requiring a code release.
func modelForBoard(board string) string {
	for _, model := range models {
		if model.Board == board {
			return model.Name
		}
	}

	return strings.ToLower(board)
}

func sameModel(left, right string) bool {
	leftBoard, leftErr := boardFor(left)
	rightBoard, rightErr := boardFor(right)

	return leftErr == nil && rightErr == nil && leftBoard == rightBoard
}

func orderedModels(boards map[string]bool) []modelBoard {
	ordered := make([]modelBoard, 0, len(boards))
	for _, model := range models {
		if boards[model.Board] {
			ordered = append(ordered, modelBoard(model))
		}
	}
	var added []string
	for board := range boards {
		if !slices.ContainsFunc(ordered, func(model modelBoard) bool { return model.Board == board }) {
			added = append(added, board)
		}
	}
	slices.Sort(added)
	for _, board := range added {
		ordered = append(ordered, modelBoard{strings.ToLower(board), board})
	}

	return ordered
}

func catalogModels(lookup catalogLookup, requested modelBoard, cutoff time.Time, track Track, log io.Writer) ([]modelBoard, error) {
	if requested.Name != modelAll {
		return []modelBoard{requested}, nil
	}
	entries, err := lookup.product()
	if err != nil {
		return nil, err
	}
	boards := map[string]bool{}
	for _, entry := range entries {
		if !track.candidate(entry, cutoff) {
			continue
		}
		if !validPlatform(entry.Platform) {
			if _, err := fmt.Fprintf(log, "Skipped firmware catalog entry %s with invalid platform %q\n", entry.ID, entry.Platform); err != nil {
				return nil, fmt.Errorf("report skipped firmware catalog entry: %w", err)
			}
			continue
		}
		boards[entry.Platform] = true
	}
	if len(boards) == 0 {
		return nil, errCatalogPairRequired
	}

	return orderedModels(boards), nil
}

func validPlatform(platform string) bool {
	return validModel.MatchString(strings.ToLower(platform)) && strings.ToUpper(platform) == platform
}

func (track Track) publishedModels(tags string) []modelBoard {
	boards := map[string]bool{}
	for tag := range strings.FieldsSeq(tags) {
		model, _, found := strings.Cut(tag, "-")
		board, err := boardFor(model)
		if found && err == nil && len(track.publishedVersions(tag, model)) > 0 {
			boards[board] = true
		}
	}

	return orderedModels(boards)
}
