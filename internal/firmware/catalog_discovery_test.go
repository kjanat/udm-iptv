package firmware

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var errSkippedEntryLogWriteFailed = errors.New("skipped entry log write failed")

type failingLogWriter struct{}

func (failingLogWriter) Write([]byte) (int, error) { return 0, errSkippedEntryLogWriteFailed }

type fakeFirmwareCatalogServer struct {
	entries        []catalogRelease
	rejectPlatform func(platform string, filtered bool) bool

	mutex   sync.Mutex
	queries []url.Values
}

func (server *fakeFirmwareCatalogServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	server.mutex.Lock()
	server.queries = append(server.queries, query)
	server.mutex.Unlock()
	equalities := map[string]string{}
	for _, filter := range query["filter"] {
		field, value, _ := strings.Cut(strings.TrimPrefix(filter, "eq~~"), "~~")
		equalities[field] = value
	}
	platform, filtered := equalities["platform"]
	if server.rejectPlatform != nil && server.rejectPlatform(platform, filtered) {
		http.Error(writer, "unavailable", http.StatusServiceUnavailable)
		return
	}
	var document catalogDocument
	if equalities["product"] == "unifi-dream" && query.Get("sort") == "-created" {
		document.Embedded.Firmware = server.newestEntriesOnPlatform(platform, filtered, query.Get("limit"))
	}
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(document); err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
	}
}

func (server *fakeFirmwareCatalogServer) newestEntriesOnPlatform(platform string, filtered bool, requestedLimit string) []catalogRelease {
	limit := 25
	if requested, err := strconv.Atoi(requestedLimit); err == nil {
		limit = requested
	}
	var entries []catalogRelease
	for _, entry := range server.entries {
		if !filtered || strings.EqualFold(platform, entry.Platform) {
			entries = append(entries, entry)
		}
	}
	slices.SortStableFunc(entries, func(left, right catalogRelease) int { return right.Created.Compare(left.Created) })

	return entries[:min(limit, len(entries))]
}

func (server *fakeFirmwareCatalogServer) requestedPlatformFilters() []string {
	server.mutex.Lock()
	defer server.mutex.Unlock()
	var platforms []string
	for _, query := range server.queries {
		for _, filter := range query["filter"] {
			if platform, found := strings.CutPrefix(filter, "eq~~platform~~"); found {
				platforms = append(platforms, platform)
			}
		}
	}

	return platforms
}

func startFakeFirmwareCatalogServer(t *testing.T, server *fakeFirmwareCatalogServer) string {
	t.Helper()
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	return httpServer.URL + "/api/firmware"
}

func validCatalogEntry(id, platform, version string, created time.Time) catalogRelease {
	entry := catalogRelease{ID: id, Platform: platform, Channel: channelRelease, Version: "v" + version + "+1", Created: created, SHA256: strings.Repeat("a", 64)}
	entry.Links.Data.Href = "https://fw-download.ubnt.com/firmware.bin"

	return entry
}

func udmProReleasePair(newest time.Time) []catalogRelease {
	return []catalogRelease{
		validCatalogEntry("udmpro-newer", "UDMPRO", "5.1.10", newest),
		validCatalogEntry("udmpro-older", "UDMPRO", "5.1.9", newest.Add(-time.Hour)),
	}
}

func pinnedBoardReleases(t *testing.T, created time.Time) []catalogRelease {
	t.Helper()
	pins, err := pinnedBuilds()
	if err != nil {
		t.Fatal(err)
	}
	entries := make([]catalogRelease, 0, len(pins))
	for _, pin := range pins {
		entries = append(entries, validCatalogEntry(pin.Platform+"-release", pin.Platform, "5.1.33", created))
	}

	return entries
}

func catalogWithRarelyUpdatedBoardBeyondEntryLimit(newest time.Time) []catalogRelease {
	fillerBoards := []string{"UDR", "UDW", "UX"}
	entries := make([]catalogRelease, 0, catalogEntryLimit+1)
	for index := range catalogEntryLimit - 1 {
		board := fillerBoards[index%len(fillerBoards)]
		version := fmt.Sprintf("5.0.%d", index/len(fillerBoards))
		entries = append(entries, validCatalogEntry(fmt.Sprintf("filler-%d", index), board, version, newest.Add(-time.Duration(index)*time.Minute)))
	}

	return append(entries, udmProReleasePair(newest.Add(-time.Duration(catalogEntryLimit)*time.Minute))...)
}

func assertUDMProPairIsOldAndNewRelease(t *testing.T, matrix Matrix) {
	t.Helper()
	index := slices.IndexFunc(matrix.Include, func(pair Pair) bool { return pair.Model == "udmpro" })
	if index < 0 {
		t.Fatalf("udmpro missing from matrix: %+v", matrix)
	}
	pair := matrix.Include[index]
	if len(pair.Firmwares) != releasesInPair || pair.Firmwares[0].Version != "5.1.9" || pair.Firmwares[1].Version != "5.1.10" {
		t.Fatalf("udmpro pair = %+v", pair)
	}
}

func TestDiscoverFindsBoardPairBeyondProductWideEntryLimit(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, model := range []string{"udmpro", modelAll} {
		t.Run(model, func(t *testing.T) {
			t.Parallel()
			server := &fakeFirmwareCatalogServer{entries: catalogWithRarelyUpdatedBoardBeyondEntryLimit(cutoff)}
			endpoint := startFakeFirmwareCatalogServer(t, server)
			matrix, err := Discover(t.Context(), http.DefaultClient, endpoint, testImage, model, cutoff, ReleaseTrack(), io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			assertUDMProPairIsOldAndNewRelease(t, matrix)
			if !slices.Contains(server.requestedPlatformFilters(), "UDMPRO") {
				t.Fatalf("udmpro was never queried with a platform filter: %v", server.requestedPlatformFilters())
			}
		})
	}
}

func TestDiscoverSkipsAndReportsInvalidPlatformEntryOfAnotherModel(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	entries := append([]catalogRelease{validCatalogEntry("invalid-platform-entry", "UDM PRO", "5.1.11", cutoff)}, udmProReleasePair(cutoff.Add(-time.Hour))...)
	for _, test := range []struct {
		model            string
		reportsSkipLogID bool
	}{
		{"udmpro", false},
		{modelAll, true},
	} {
		t.Run(test.model, func(t *testing.T) {
			t.Parallel()
			endpoint := startFakeFirmwareCatalogServer(t, &fakeFirmwareCatalogServer{entries: entries})
			var log bytes.Buffer
			matrix, err := Discover(t.Context(), http.DefaultClient, endpoint, testImage, test.model, cutoff, ReleaseTrack(), &log)
			if err != nil {
				t.Fatal(err)
			}
			if len(matrix.Include) != 1 {
				t.Fatalf("matrix = %+v", matrix)
			}
			assertUDMProPairIsOldAndNewRelease(t, matrix)
			if strings.Contains(log.String(), "invalid-platform-entry") != test.reportsSkipLogID {
				t.Fatalf("skip report = %q", log.String())
			}
		})
	}
}

func TestDiscoverFailsModelOnItsOwnInvalidPlatformEntry(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ownInvalidEntry := validCatalogEntry("lowercase-platform-entry", "udmpro", "5.1.11", cutoff)
	releaseEntries := append([]catalogRelease{ownInvalidEntry}, udmProReleasePair(cutoff.Add(-time.Hour))...)
	pinnedEntries := append([]catalogRelease{ownInvalidEntry}, pinnedBoardReleases(t, cutoff.Add(-time.Hour))...)
	for _, test := range []struct {
		model   string
		track   Track
		entries []catalogRelease
	}{
		{"udmpro", ReleaseTrack(), releaseEntries},
		{modelAll, ReleaseTrack(), releaseEntries},
		{"udmpro", PinnedTrack(), pinnedEntries},
		{modelAll, PinnedTrack(), pinnedEntries},
	} {
		t.Run(test.model+"/"+test.track.latestAlias(), func(t *testing.T) {
			t.Parallel()
			endpoint := startFakeFirmwareCatalogServer(t, &fakeFirmwareCatalogServer{entries: test.entries})
			_, err := Discover(t.Context(), http.DefaultClient, endpoint, testImage, test.model, cutoff, test.track, io.Discard)
			if !errors.Is(err, errInvalidReleaseMetadata) || !strings.Contains(err.Error(), "lowercase-platform-entry") || !strings.Contains(err.Error(), "udmpro") {
				t.Fatalf("own invalid entry accepted or unnamed: %v", err)
			}
		})
	}
}

func TestDiscoverFailsWhenPlatformResponseReachesEntryLimit(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	entries := make([]catalogRelease, 0, catalogEntryLimit)
	for index := range catalogEntryLimit {
		entries = append(entries, validCatalogEntry(fmt.Sprintf("udmpro-%d", index), "UDMPRO", fmt.Sprintf("5.1.%d", index), cutoff.Add(-time.Duration(index)*time.Minute)))
	}
	endpoint := startFakeFirmwareCatalogServer(t, &fakeFirmwareCatalogServer{entries: entries})
	_, err := Discover(t.Context(), http.DefaultClient, endpoint, testImage, "udmpro", cutoff, ReleaseTrack(), io.Discard)
	if !errors.Is(err, errCatalogEntryLimitReached) || !strings.Contains(err.Error(), "UDMPRO") {
		t.Fatalf("truncated platform response accepted: %v", err)
	}
}

func TestDiscoverPinnedTrackQueriesEveryPinnedBoard(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	entries := pinnedBoardReleases(t, cutoff)
	pinnedBoards := make([]string, 0, len(entries))
	for _, entry := range entries {
		pinnedBoards = append(pinnedBoards, entry.Platform)
	}
	server := &fakeFirmwareCatalogServer{entries: entries}
	endpoint := startFakeFirmwareCatalogServer(t, server)
	matrix, err := Discover(t.Context(), http.DefaultClient, endpoint, testImage, modelAll, cutoff, PinnedTrack(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(matrix.Include) != len(entries) || !slices.Equal(server.requestedPlatformFilters(), pinnedBoards) {
		t.Fatalf("matrix = %+v, platform queries = %v", matrix, server.requestedPlatformFilters())
	}
	for _, pair := range matrix.Include {
		if pair.Firmwares[0].Version != "5.1.33" || pair.Firmwares[1].Version != "6.0.7" {
			t.Fatalf("pinned pair = %+v", pair)
		}
	}
	missing := startFakeFirmwareCatalogServer(t, &fakeFirmwareCatalogServer{entries: entries[1:]})
	if _, err := Discover(t.Context(), http.DefaultClient, missing, testImage, modelAll, cutoff, PinnedTrack(), io.Discard); !errors.Is(err, errCatalogPairRequired) {
		t.Fatalf("pinned board without a release accepted: %v", err)
	}
}

func TestDiscoverReturnsEveryCatalogQueryFailure(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rejectProductQuery := func(_ string, filtered bool) bool { return !filtered }
	rejectPlatformQuery := func(_ string, filtered bool) bool { return filtered }
	for _, test := range []struct {
		name   string
		model  string
		track  Track
		reject func(string, bool) bool
	}{
		{"release all product query", modelAll, ReleaseTrack(), rejectProductQuery},
		{"release all platform query", modelAll, ReleaseTrack(), rejectPlatformQuery},
		{"release selected platform query", "udmpro", ReleaseTrack(), rejectPlatformQuery},
		{"pinned all platform query", modelAll, PinnedTrack(), rejectPlatformQuery},
		{"pinned selected platform query", "udmpro", PinnedTrack(), rejectPlatformQuery},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			endpoint := startFakeFirmwareCatalogServer(t, &fakeFirmwareCatalogServer{entries: udmProReleasePair(cutoff), rejectPlatform: test.reject})
			_, err := Discover(t.Context(), http.DefaultClient, endpoint, testImage, test.model, cutoff, test.track, io.Discard)
			if !errors.Is(err, errCatalogStatus) || !strings.Contains(err.Error(), "HTTP 503") {
				t.Fatalf("catalog query failure lost: %v", err)
			}
		})
	}
}

func TestDiscoverReturnsSkippedEntryReportFailure(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	entries := append([]catalogRelease{validCatalogEntry("invalid-platform-entry", "UDM PRO", "5.1.11", cutoff)}, udmProReleasePair(cutoff.Add(-time.Hour))...)
	endpoint := startFakeFirmwareCatalogServer(t, &fakeFirmwareCatalogServer{entries: entries})
	_, err := Discover(t.Context(), http.DefaultClient, endpoint, testImage, modelAll, cutoff, ReleaseTrack(), failingLogWriter{})
	if !errors.Is(err, errSkippedEntryLogWriteFailed) {
		t.Fatalf("skipped entry report failure lost: %v", err)
	}
}

var errCatalogTransportFailed = errors.New("catalog transport failed")

func TestDiscoverReturnsInputTransportAndSelectionFailures(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	respond := func(response *http.Response, err error) *http.Client {
		return &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { return response, err })}
	}
	singleRelease := startFakeFirmwareCatalogServer(t, &fakeFirmwareCatalogServer{entries: udmProReleasePair(cutoff)[:1]})
	for _, test := range []struct {
		name     string
		client   *http.Client
		endpoint string
		image    string
		want     string
	}{
		{"unparsable endpoint", http.DefaultClient, "://catalog", testImage, "parse firmware catalog endpoint"},
		{"invalid image", respond(nil, errCatalogTransportFailed), "https://example.invalid/catalog", "docker.io/example/unifi-os", errInvalidImageRepository.Error()},
		{"transport failure", respond(nil, errCatalogTransportFailed), "https://example.invalid/catalog", testImage, errCatalogTransportFailed.Error()},
		{"undecodable response", respond(&http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{"))}, nil), "https://example.invalid/catalog", testImage, "decode firmware catalog"},
		{"single release", http.DefaultClient, singleRelease, testImage, errCatalogPairRequired.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := Discover(t.Context(), test.client, test.endpoint, test.image, "udmpro", cutoff, ReleaseTrack(), io.Discard)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}
