// Package firmware builds and publishes tested UniFi OS images.
package firmware

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// CatalogURL is Ubiquiti's firmware catalog API endpoint.
const CatalogURL = "https://fw-update.ui.com/api/firmware"

const (
	// releasesInPair is the old and new firmware release a migration needs.
	releasesInPair = 2
	// catalogResponseLimit bounds the firmware catalog HTTP response body.
	catalogResponseLimit = 16 << 20
	// The catalog API ignores offset, page and skip parameters and returns at
	// most this many entries per query.
	catalogEntryLimit = 1000
	// channelRelease and channelBeta are Ubiquiti's names for the channels that
	// carry console firmware.
	channelRelease = "release"
	channelBeta    = "beta-public"
	// trackRelease and trackBeta are the names --track accepts.
	trackRelease = "release"
	trackBeta    = "beta"
	trackPinned  = "pinned"
	modelAll     = "all"
)

var (
	errUnknownModel           = errors.New("unknown model")
	errInvalidImageRepository = errors.New("invalid image repository")
	errReleasePairRequired    = errors.New("two firmware releases required")
	errInvalidReleaseMetadata = errors.New("invalid firmware metadata")
	errUnorderedReleases      = errors.New("firmware releases must be distinct and ascending")
	errCatalogStatus          = errors.New("firmware catalog")
	errCatalogPairRequired    = errors.New("two firmware releases required on the selected track")
	errPublishedPairRequired  = errors.New("two published firmware versions required")
)

var errCatalogEntryLimitReached = errors.New("firmware catalog response reached its entry limit")

var models = []struct{ Name, Board string }{
	{"udm", "UDM"},
	{"udmpro", "UDMPRO"},
	{"udmse", "UDMPROSE"},
	{"udmpromax", "UDMPROMAX"},
	{"udmbeast", "UDMEA4C"},
}

// Release is one downloadable firmware image for a board.
type Release struct {
	Board   string `json:"board"`
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
}

// Pair is a model's old and new firmware, and the container image tags built for both.
type Pair struct {
	Model     string    `json:"model"`
	Firmwares []Release `json:"firmwares,omitempty"`
	From      string    `json:"from"`
	To        string    `json:"to"`
}

// Matrix is a GitHub Actions build matrix of firmware pairs.
type Matrix struct {
	Include []Pair `json:"include"`
}

type catalogRelease struct {
	ID       string    `json:"id"`
	Platform string    `json:"platform"`
	Channel  string    `json:"channel"`
	Version  string    `json:"version"`
	Created  time.Time `json:"created"`
	SHA256   string    `json:"sha256_checksum"`
	Links    struct {
		Data struct {
			Href string `json:"href"`
		} `json:"data"`
	} `json:"_links"`
}

type catalogDocument struct {
	Embedded struct {
		Firmware []catalogRelease `json:"firmware"`
	} `json:"_embedded"`
}

// Track is the set of firmware channels a matrix draws from, and whether a
// prerelease version counts as a candidate. The zero value selects releases.
type Track struct {
	Channels   []string
	Prerelease bool
}

// ReleaseTrack is the channel every console is offered.
func ReleaseTrack() Track { return Track{Channels: []string{channelRelease}} }

// BetaTrack adds the channel carrying beta and release-candidate builds.
func BetaTrack() Track {
	return Track{Channels: []string{channelRelease, channelBeta}, Prerelease: true}
}

// PinnedTrack exercises explicitly recorded builds absent from the catalog.
// Its image tags and moving aliases stay separate from released firmware.
func PinnedTrack() Track { return Track{Channels: []string{trackPinned}, Prerelease: true} }

func (track Track) pinned() bool { return slices.Contains(track.Channels, trackPinned) }

// TrackNamed returns the track name selects, and whether that name exists.
func TrackNamed(name string) (Track, bool) {
	switch name {
	case "", trackRelease:
		return ReleaseTrack(), true
	case trackBeta:
		return BetaTrack(), true
	case trackPinned:
		return PinnedTrack(), true
	}

	return Track{}, false
}

func (track Track) carries(channel string) bool {
	if track.Channels == nil {
		return channel == channelRelease
	}
	return slices.Contains(track.Channels, channel)
}

// accepts reports whether version is a candidate on this track. Build metadata
// never is, since two builds of one version are the same firmware.
func (track Track) accepts(version string) bool {
	core, _, _ := strings.Cut(version, "-")
	if strings.Count(core, ".") != 2 || !semver.IsValid("v"+version) || semver.Build("v"+version) != "" {
		return false
	}
	if semver.Prerelease("v"+version) == "" {
		return true
	}

	return track.Prerelease
}

func compare(a, b string) int { return semver.Compare("v"+a, "v"+b) }

func (track Track) versionTag(model, version string) string {
	if track.pinned() {
		return model + "-pinned-" + version
	}
	if track.Prerelease {
		return model + "-beta-" + version
	}
	return model + "-" + version
}

func (track Track) latestAlias() string {
	if track.pinned() {
		return trackPinned
	}
	if track.Prerelease {
		return trackBeta
	}
	return "latest"
}

func boardFor(model string) (string, error) {
	for _, item := range models {
		if item.Name == model {
			return item.Board, nil
		}
	}

	if validModel.MatchString(model) && model != modelAll {
		return strings.ToUpper(model), nil
	}

	return "", fmt.Errorf("%w: %s", errUnknownModel, model)
}

var (
	downloadURL = regexp.MustCompile(`^https://fw-download\.ubnt\.com/[A-Za-z0-9/_.-]+\.bin$`)
	imageName   = regexp.MustCompile(`^ghcr\.io/[a-z0-9][a-z0-9_.-]*/unifi-os$`)
	validModel  = regexp.MustCompile(`^[a-z][a-z0-9]*$`)
)

// ValidateImage reports whether image is a valid ghcr.io/*/unifi-os repository.
func ValidateImage(image string) error {
	if !imageName.MatchString(image) {
		return fmt.Errorf("%w: %s", errInvalidImageRepository, image)
	}

	return nil
}

// ValidatePair reports whether releases is a distinct, ascending release pair
// for model.
func ValidatePair(model string, releases []Release) error {
	return ReleaseTrack().ValidatePair(model, releases)
}

// ValidatePair reports whether releases is a distinct, ascending pair for model
// on this track.
func (track Track) ValidatePair(model string, releases []Release) error {
	board, err := boardFor(model)
	if err != nil {
		return err
	}
	if len(releases) != releasesInPair {
		return fmt.Errorf("%w for %s", errReleasePairRequired, model)
	}
	for _, release := range releases {
		checksum, err := hex.DecodeString(release.SHA256)
		if release.Board != board || !track.accepts(release.Version) || !downloadURL.MatchString(release.URL) || err != nil || len(checksum) != 32 {
			return fmt.Errorf("%w for %s", errInvalidReleaseMetadata, model)
		}
	}
	if compare(releases[0].Version, releases[1].Version) >= 0 {
		return errUnorderedReleases
	}

	return nil
}

// Discover fetches the two highest firmware versions per model on track from
// endpoint and writes one line to log for each catalog entry it skips.
func Discover(ctx context.Context, client *http.Client, endpoint, image, model string, cutoff time.Time, track Track, log io.Writer) (Matrix, error) {
	address, err := url.Parse(endpoint)
	if err != nil {
		return Matrix{}, fmt.Errorf("parse firmware catalog endpoint %s: %w", endpoint, err)
	}
	lookup := catalogLookup{
		product: func() ([]catalogRelease, error) {
			return fetchCatalogEntries(ctx, client, catalogQueryAddress(*address))
		},
		platform: func(board string) ([]catalogRelease, error) {
			entries, err := fetchCatalogEntries(ctx, client, catalogQueryAddress(*address, "eq~~platform~~"+board))
			if err != nil {
				return nil, err
			}
			if len(entries) >= catalogEntryLimit {
				return nil, fmt.Errorf("%w: %d entries for %s", errCatalogEntryLimitReached, len(entries), board)
			}

			return entries, nil
		},
	}

	return track.selectCatalog(lookup, image, model, cutoff, log)
}

type catalogLookup struct {
	product  func() ([]catalogRelease, error)
	platform func(board string) ([]catalogRelease, error)
}

func catalogQueryAddress(endpoint url.URL, filters ...string) string {
	query := endpoint.Query()
	query.Add("filter", "eq~~product~~unifi-dream")
	// The catalog API honours one equality per field, and the beta track spans
	// two channels.
	for _, filter := range filters {
		query.Add("filter", filter)
	}
	query.Set("sort", "-created")
	query.Set("limit", strconv.Itoa(catalogEntryLimit))
	endpoint.RawQuery = query.Encode()

	return endpoint.String()
}

func fetchCatalogEntries(ctx context.Context, client *http.Client, address string) ([]catalogRelease, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fmt.Errorf("build firmware catalog request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch firmware catalog: %w", err)
	}
	entries, result := catalogEntriesFromResponse(response)
	if closeErr := response.Body.Close(); closeErr != nil {
		result = errors.Join(result, fmt.Errorf("close firmware catalog response: %w", closeErr))
	}

	return entries, result
}

func catalogEntriesFromResponse(response *http.Response) ([]catalogRelease, error) {
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: HTTP %d", errCatalogStatus, response.StatusCode)
	}

	return decodeCatalog(io.LimitReader(response.Body, catalogResponseLimit))
}

// SelectCatalog picks the latest two stable, non-prerelease firmware versions
// per model from a catalog API response.
func SelectCatalog(reader io.Reader, image, model string, cutoff time.Time, log io.Writer) (Matrix, error) {
	return ReleaseTrack().SelectCatalog(reader, image, model, cutoff, log)
}

// SelectCatalog picks the two highest firmware versions on this track per model
// and writes one line to log for each catalog entry it skips.
func (track Track) SelectCatalog(reader io.Reader, image, model string, cutoff time.Time, log io.Writer) (Matrix, error) {
	entries, err := decodeCatalog(reader)
	if err != nil {
		return Matrix{}, err
	}

	return track.selectCatalog(catalogDocumentLookup(entries), image, model, cutoff, log)
}

func catalogDocumentLookup(entries []catalogRelease) catalogLookup {
	return catalogLookup{
		product: func() ([]catalogRelease, error) { return entries, nil },
		platform: func(board string) ([]catalogRelease, error) {
			var matched []catalogRelease
			for _, entry := range entries {
				// The catalog API matches platform filters case-insensitively.
				if strings.EqualFold(entry.Platform, board) {
					matched = append(matched, entry)
				}
			}

			return matched, nil
		},
	}
}

func (track Track) selectCatalog(lookup catalogLookup, image, model string, cutoff time.Time, log io.Writer) (Matrix, error) {
	requested, err := validateCatalogSelectors(image, model)
	if err != nil {
		return Matrix{}, err
	}
	if track.pinned() {
		return selectPinnedCatalog(lookup, image, requested, cutoff)
	}
	devices, err := catalogModels(lookup, requested, cutoff, track, log)
	if err != nil {
		return Matrix{}, err
	}
	matrix := Matrix{}
	for _, device := range devices {
		candidates, err := boardCandidates(lookup, device, cutoff, track)
		if err != nil {
			return Matrix{}, err
		}
		if len(candidates) == 0 {
			return Matrix{}, fmt.Errorf("%w: %s", errUnknownModel, device.Name)
		}
		pair, err := track.catalogPair(device.Name, device.Board, image, newestPerVersion(candidates, device.Board, cutoff, track))
		if err != nil {
			return Matrix{}, err
		}
		matrix.Include = append(matrix.Include, pair)
	}

	return matrix, nil
}

func boardCandidates(lookup catalogLookup, device modelBoard, cutoff time.Time, track Track) ([]catalogRelease, error) {
	entries, err := lookup.platform(device.Board)
	if err != nil {
		return nil, err
	}
	var candidates []catalogRelease
	for _, entry := range entries {
		if !track.candidate(entry, cutoff) {
			continue
		}
		if entry.Platform != device.Board {
			return nil, fmt.Errorf("%w for %s: entry %s has platform %q", errInvalidReleaseMetadata, device.Name, entry.ID, entry.Platform)
		}
		candidates = append(candidates, entry)
	}

	return candidates, nil
}

func (track Track) candidate(entry catalogRelease, cutoff time.Time) bool {
	version, _, _ := strings.Cut(strings.TrimPrefix(entry.Version, "v"), "+")

	return !entry.Created.After(cutoff) && track.carries(entry.Channel) && track.accepts(version)
}

func validateCatalogSelectors(image, model string) (modelBoard, error) {
	err := ValidateImage(image)
	if err != nil {
		return modelBoard{}, err
	}
	if model == modelAll {
		return modelBoard{Name: modelAll}, nil
	}
	board, err := boardFor(model)

	return modelBoard{model, board}, err
}

func decodeCatalog(reader io.Reader) ([]catalogRelease, error) {
	var catalog catalogDocument
	err := json.NewDecoder(reader).Decode(&catalog)
	if err != nil {
		return nil, fmt.Errorf("decode firmware catalog: %w", err)
	}

	return catalog.Embedded.Firmware, nil
}

func newestPerVersion(entries []catalogRelease, board string, cutoff time.Time, track Track) map[string]catalogRelease {
	latest := make(map[string]catalogRelease)
	for _, entry := range entries {
		if entry.Platform != board || !track.candidate(entry, cutoff) {
			continue
		}
		version, _, _ := strings.Cut(strings.TrimPrefix(entry.Version, "v"), "+")
		previous, exists := latest[version]
		if !exists || entry.Created.After(previous.Created) {
			latest[version] = entry
		}
	}

	return latest
}

func (track Track) catalogPair(name, board, image string, latest map[string]catalogRelease) (Pair, error) {
	versions := make([]string, 0, len(latest))
	for version := range latest {
		versions = append(versions, version)
	}
	slices.SortFunc(versions, compare)
	if len(versions) < releasesInPair {
		return Pair{}, fmt.Errorf("%w for %s", errCatalogPairRequired, name)
	}
	pair := Pair{Model: name}
	for _, version := range versions[len(versions)-2:] {
		entry := latest[version]
		pair.Firmwares = append(pair.Firmwares, Release{board, version, entry.Links.Data.Href, entry.SHA256})
	}
	err := track.ValidatePair(name, pair.Firmwares)
	if err != nil {
		return Pair{}, err
	}
	pair.From, pair.To = image+":"+track.versionTag(name, versions[len(versions)-2]), image+":"+track.versionTag(name, versions[len(versions)-1])

	return pair, nil
}

// Published selects the latest two published firmware tags per model.
func Published(tags, image string) (Matrix, error) {
	return ReleaseTrack().Published(tags, image)
}

// Published selects version tags accepted by this track.
func (track Track) Published(tags, image string) (Matrix, error) {
	err := ValidateImage(image)
	if err != nil {
		return Matrix{}, err
	}
	if track.pinned() {
		return publishedPins(tags, image)
	}
	matrix := Matrix{}
	for _, device := range track.publishedModels(tags) {
		selected := track.publishedVersions(tags, device.Name)
		versions := make([]string, 0, len(selected))
		for version := range selected {
			versions = append(versions, version)
		}
		slices.SortFunc(versions, compare)
		if len(versions) < releasesInPair {
			// Newly published models may have only one image so far; they must
			// not prevent testing complete upgrade pairs on other models.
			continue
		}
		matrix.Include = append(matrix.Include, Pair{Model: device.Name, From: image + ":" + selected[versions[len(versions)-2]], To: image + ":" + selected[versions[len(versions)-1]]})
	}
	if len(matrix.Include) == 0 {
		return Matrix{}, errPublishedPairRequired
	}

	return matrix, nil
}

func (track Track) publishedVersions(tags, model string) map[string]string {
	selected := make(map[string]string)
	for tag := range strings.FieldsSeq(tags) {
		name, version, found := strings.Cut(tag, "-")
		if !found || !sameModel(name, model) {
			continue
		}
		beta := false
		if track.pinned() {
			version, found = strings.CutPrefix(version, trackPinned+"-")
			if !found {
				continue
			}
		} else if track.Prerelease {
			version, beta = strings.CutPrefix(version, "beta-")
		}
		if track.accepts(version) && (selected[version] == "" || beta) {
			selected[version] = tag
		}
	}
	return selected
}
