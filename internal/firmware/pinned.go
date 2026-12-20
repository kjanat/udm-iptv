package firmware

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"time"
)

// These explicit builds and checksums were preserved from master's
// .github/actions/unifi-os-matrix/pinned.json when the shell pipeline migrated.
// Ubiquiti's public firmware catalog does not list these Early Access builds.
//
//go:embed pinned.json
var pinnedJSON []byte

type pinnedBuild struct {
	Platform string `json:"platform"`
	Version  string `json:"version"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
}

func selectPinnedCatalog(lookup catalogLookup, image string, requested modelBoard, cutoff time.Time) (Matrix, error) {
	selected, err := requestedPinnedCandidates(lookup, requested, cutoff)
	if err != nil {
		return Matrix{}, err
	}
	pins, err := pinnedBuilds()
	if err != nil {
		return Matrix{}, err
	}
	matrix := Matrix{Include: []Pair{}}
	for _, pin := range pins {
		name, candidates := modelForBoard(pin.Platform), selected
		if requested.Name != modelAll {
			if !sameModel(requested.Name, name) {
				continue
			}
			name = requested.Name
		} else if candidates, err = boardCandidates(lookup, modelBoard{name, pin.Platform}, cutoff, ReleaseTrack()); err != nil {
			return Matrix{}, err
		}
		pair, upgrade, err := pinnedPair(pin, name, image, newestPerVersion(candidates, pin.Platform, cutoff, ReleaseTrack()))
		if err != nil {
			return Matrix{}, err
		}
		if upgrade {
			matrix.Include = append(matrix.Include, pair)
		}
	}
	return matrix, nil
}

func requestedPinnedCandidates(lookup catalogLookup, requested modelBoard, cutoff time.Time) ([]catalogRelease, error) {
	if requested.Name == modelAll {
		return nil, nil
	}
	candidates, err := boardCandidates(lookup, requested, cutoff, ReleaseTrack())
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: %s", errUnknownModel, requested.Name)
	}

	return candidates, nil
}

func pinnedPair(pin pinnedBuild, name, image string, latest map[string]catalogRelease) (Pair, bool, error) {
	from, found := newestRelease(latest)
	if !found {
		return Pair{}, false, fmt.Errorf("%w for %s on track %s", errCatalogPairRequired, name, trackPinned)
	}
	// An archived build stops being an upgrade once releases catch up.
	if compare(from.Version, pin.Version) >= 0 {
		return Pair{}, false, nil
	}
	pair := Pair{Model: name, Firmwares: []Release{
		from,
		{Board: pin.Platform, Version: pin.Version, URL: pin.URL, SHA256: pin.SHA256},
	}}
	track := PinnedTrack()
	if err := track.ValidatePair(name, pair.Firmwares); err != nil {
		return Pair{}, false, fmt.Errorf("validate %s track pair: %w", trackPinned, err)
	}
	pair.From = image + ":" + track.versionTag(name, from.Version)
	pair.To = image + ":" + track.versionTag(name, pin.Version)

	return pair, true, nil
}

func newestRelease(entries map[string]catalogRelease) (Release, bool) {
	var newest Release
	for version, entry := range entries {
		if newest.Version == "" || compare(version, newest.Version) > 0 {
			newest = Release{Board: entry.Platform, Version: version, URL: entry.Links.Data.Href, SHA256: entry.SHA256}
		}
	}

	return newest, newest.Version != ""
}

func pinnedBuilds() ([]pinnedBuild, error) {
	var pins []pinnedBuild
	if err := json.Unmarshal(pinnedJSON, &pins); err != nil {
		return nil, fmt.Errorf("decode pinned firmware builds: %w", err)
	}

	return pins, nil
}

// The shell pipeline published these exact versions before tracks had their
// own tags. Reuse those images until a pinned-tagged replacement is published.
// Pins without a complete published pair cannot run a lifecycle test yet.
func publishedPins(tags, image string) (Matrix, error) {
	pins, err := pinnedBuilds()
	if err != nil {
		return Matrix{}, err
	}
	matrix := Matrix{Include: []Pair{}}
	for _, pin := range pins {
		model := modelForBoard(pin.Platform)
		versions := ReleaseTrack().publishedVersions(tags, model)
		maps.Copy(versions, PinnedTrack().publishedVersions(tags, model))
		to := versions[pin.Version]
		if to == "" {
			continue
		}
		fromVersion := ""
		for version := range versions {
			if compare(version, pin.Version) < 0 && (fromVersion == "" || compare(version, fromVersion) > 0) {
				fromVersion = version
			}
		}
		if fromVersion != "" {
			matrix.Include = append(matrix.Include, Pair{Model: model, From: image + ":" + versions[fromVersion], To: image + ":" + to})
		}
	}

	return matrix, nil
}
