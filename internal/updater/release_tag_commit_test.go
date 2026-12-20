package updater

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	gitremoterefs "github.com/kjanat/git-remote-refs/go"
)

// The kjanat-udm-iptv fixtures are the responses github.com sent to git-remote-refs v0.6.0 for refs/tags/v5.0.0-preview.13, and the blob fixture is `git pack-objects` output for a tag that names a blob.
const (
	recordedGitHubReleaseTagFixtureDirectoryPath      = "testdata/git-smart-http/kjanat-udm-iptv-v5.0.0-preview.13"
	recordedGitHubReleaseTag                          = "v5.0.0-preview.13"
	recordedGitHubReleaseTagObjectID                  = "34620ce2ff8aba5afdeb1bc89ea2313a894c1575"
	recordedGitHubReleaseTagCommit                    = "2a06adb042a3f041e9aecba7dcf1843bdf2680bd"
	previousGitHubReleaseTagCommit                    = "e0797a83302f82243323c1ffccf9428883af546b"
	tagPointingAtBlobPackPath                         = "testdata/git-smart-http/tag-pointing-at-blob/fetch.pack"
	tagPointingAtBlobObjectID                         = "4e8e5a69de61037d073bf05fe6d27c3cc8937040"
	fakeGitSmartHTTPRepositoryPath                    = "/kjanat/udm-iptv.git"
	gitPacketLineLengthPrefixBytes                    = 4
	gitSideBandPackDataChannel                   byte = 1
)

type fakeGitSmartHTTPServerResponses struct {
	discoveryStatus int
	discovery       []byte
	listing         []byte
	fetch           []byte
}

type fakeGitSmartHTTPServerRequests struct {
	mutex    sync.Mutex
	listings []string
	fetches  []string
}

func (requests *fakeGitSmartHTTPServerRequests) snapshot() ([]string, []string) {
	requests.mutex.Lock()
	defer requests.mutex.Unlock()

	return append([]string(nil), requests.listings...), append([]string(nil), requests.fetches...)
}

type fakeGitSmartHTTPServer struct {
	t         *testing.T
	responses fakeGitSmartHTTPServerResponses
	requests  *fakeGitSmartHTTPServerRequests
}

func startFakeGitSmartHTTPServer(t *testing.T, responses fakeGitSmartHTTPServerResponses) (string, *http.Client, *fakeGitSmartHTTPServerRequests) {
	t.Helper()
	fake := &fakeGitSmartHTTPServer{t: t, responses: responses, requests: &fakeGitSmartHTTPServerRequests{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	return server.URL + fakeGitSmartHTTPRepositoryPath, server.Client(), fake.requests
}

func (fake *fakeGitSmartHTTPServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	switch {
	case request.Method == http.MethodGet && request.URL.Path == fakeGitSmartHTTPRepositoryPath+"/info/refs" && request.URL.Query().Get("service") == "git-upload-pack":
		fake.serveDiscovery(writer)
	case request.Method == http.MethodPost && request.URL.Path == fakeGitSmartHTTPRepositoryPath+"/git-upload-pack":
		fake.serveUploadPackCommand(writer, request)
	default:
		fake.t.Errorf("unexpected request %s %s", request.Method, request.URL)
		http.NotFound(writer, request)
	}
}

func (fake *fakeGitSmartHTTPServer) serveDiscovery(writer http.ResponseWriter) {
	if fake.responses.discoveryStatus != 0 {
		http.Error(writer, http.StatusText(fake.responses.discoveryStatus), fake.responses.discoveryStatus)

		return
	}
	writeFakeGitSmartHTTPResponse(fake.t, writer, "application/x-git-upload-pack-advertisement", fake.responses.discovery)
}

func (fake *fakeGitSmartHTTPServer) serveUploadPackCommand(writer http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		fake.t.Errorf("read upload-pack request: %v", err)
	}
	fake.requests.mutex.Lock()
	defer fake.requests.mutex.Unlock()
	switch {
	case bytes.Contains(body, []byte("command=ls-refs")):
		fake.requests.listings = append(fake.requests.listings, string(body))
		writeFakeGitSmartHTTPResponse(fake.t, writer, "application/x-git-upload-pack-result", fake.responses.listing)
	case bytes.Contains(body, []byte("command=fetch")):
		fake.requests.fetches = append(fake.requests.fetches, string(body))
		writeFakeGitSmartHTTPResponse(fake.t, writer, "application/x-git-upload-pack-result", fake.responses.fetch)
	default:
		fake.t.Errorf("unexpected upload-pack command %q", body)
		http.Error(writer, "unexpected command", http.StatusBadRequest)
	}
}

func writeFakeGitSmartHTTPResponse(t *testing.T, writer http.ResponseWriter, contentType string, body []byte) {
	t.Helper()
	writer.Header().Set("Content-Type", contentType)
	if _, err := writer.Write(body); err != nil {
		t.Errorf("write fake Git response: %v", err)
	}
}

func readGitSmartHTTPFixture(t *testing.T, path string) []byte {
	t.Helper()
	document, err := os.ReadFile(filepath.FromSlash(path))
	if err != nil {
		t.Fatal(err)
	}

	return document
}

func recordedGitHubReleaseTagResponses(t *testing.T) fakeGitSmartHTTPServerResponses {
	t.Helper()

	return fakeGitSmartHTTPServerResponses{
		discovery: readGitSmartHTTPFixture(t, recordedGitHubReleaseTagFixtureDirectoryPath+"/discovery.response"),
		listing:   readGitSmartHTTPFixture(t, recordedGitHubReleaseTagFixtureDirectoryPath+"/ls-refs.response"),
		fetch:     readGitSmartHTTPFixture(t, recordedGitHubReleaseTagFixtureDirectoryPath+"/fetch.response"),
	}
}

func gitPacketLine(payload []byte) []byte {
	return append(fmt.Appendf(nil, "%04x", len(payload)+gitPacketLineLengthPrefixBytes), payload...)
}

func gitRefListing(lines ...string) []byte {
	var listing []byte
	for _, line := range lines {
		listing = append(listing, gitPacketLine([]byte(line+"\n"))...)
	}

	return append(listing, "0000"...)
}

func gitFetchResponseCarryingPack(pack []byte) []byte {
	response := gitPacketLine([]byte("packfile\n"))
	response = append(response, gitPacketLine(append([]byte{gitSideBandPackDataChannel}, pack...))...)

	return append(response, "0000"...)
}

func TestReleaseTagCommitPeelsTheRecordedAnnotatedGitHubTag(t *testing.T) {
	t.Parallel()
	repositoryURL, client, requests := startFakeGitSmartHTTPServer(t, recordedGitHubReleaseTagResponses(t))
	commit, err := resolveReleaseTagCommitThroughGitSmartHTTP(t.Context(), client, repositoryURL, recordedGitHubReleaseTag)
	if err != nil {
		t.Fatal(err)
	}
	if commit != recordedGitHubReleaseTagCommit {
		t.Fatalf("release tag commit = %q, want %s", commit, recordedGitHubReleaseTagCommit)
	}
	listings, fetches := requests.snapshot()
	if len(listings) != 1 || !strings.Contains(listings[0], "ref-prefix refs/tags/"+recordedGitHubReleaseTag+"\n") {
		t.Fatalf("ls-refs requests = %q", listings)
	}
	if len(fetches) != 1 || !strings.Contains(fetches[0], "want "+recordedGitHubReleaseTagObjectID+"\n") {
		t.Fatalf("fetch requests = %q, want one for the annotated tag object", fetches)
	}
}

func TestReleaseTagCommitAcceptsALightweightTag(t *testing.T) {
	t.Parallel()
	responses := recordedGitHubReleaseTagResponses(t)
	responses.listing = gitRefListing(recordedGitHubReleaseTagCommit + " refs/tags/" + recordedGitHubReleaseTag)
	repositoryURL, client, requests := startFakeGitSmartHTTPServer(t, responses)
	commit, err := resolveReleaseTagCommitThroughGitSmartHTTP(t.Context(), client, repositoryURL, recordedGitHubReleaseTag)
	if err != nil {
		t.Fatal(err)
	}
	if commit != recordedGitHubReleaseTagCommit {
		t.Fatalf("release tag commit = %q, want %s", commit, recordedGitHubReleaseTagCommit)
	}
	if _, fetches := requests.snapshot(); len(fetches) != 1 || !strings.Contains(fetches[0], "want "+recordedGitHubReleaseTagCommit+"\n") {
		t.Fatalf("fetch requests = %q, want one for the commit", fetches)
	}
}

func TestReleaseTagCommitReportsAMissingTag(t *testing.T) {
	t.Parallel()
	responses := recordedGitHubReleaseTagResponses(t)
	responses.listing = gitRefListing(recordedGitHubReleaseTagObjectID + " refs/tags/" + recordedGitHubReleaseTag + "-rc1")
	repositoryURL, client, requests := startFakeGitSmartHTTPServer(t, responses)
	_, err := resolveReleaseTagCommitThroughGitSmartHTTP(t.Context(), client, repositoryURL, recordedGitHubReleaseTag)
	if !errors.Is(err, errReleaseTagLookupFailed) || !errors.Is(err, errReleaseTagMissingFromGitRepository) {
		t.Fatalf("lookup of a missing tag: %v", err)
	}
	for _, named := range []string{"refs/tags/" + recordedGitHubReleaseTag, repositoryURL} {
		if !strings.Contains(err.Error(), named) {
			t.Fatalf("%v omits %s", err, named)
		}
	}
	if _, fetches := requests.snapshot(); len(fetches) != 0 {
		t.Fatalf("a missing tag fetched %q", fetches)
	}
}

func TestReleaseTagCommitNamesTheHTTPStatusOfAFailingServer(t *testing.T) {
	t.Parallel()
	repositoryURL, client, _ := startFakeGitSmartHTTPServer(t, fakeGitSmartHTTPServerResponses{discoveryStatus: http.StatusServiceUnavailable})
	_, err := resolveReleaseTagCommitThroughGitSmartHTTP(t.Context(), client, repositoryURL, recordedGitHubReleaseTag)
	if !errors.Is(err, errReleaseTagLookupFailed) {
		t.Fatalf("lookup against a failing server: %v", err)
	}
	var gitFailure *gitremoterefs.Error
	if !errors.As(err, &gitFailure) || gitFailure.Code != gitremoterefs.CodeHTTP || gitFailure.Status != http.StatusServiceUnavailable {
		t.Fatalf("error = %#v, want git-remote-refs %s with HTTP %d", gitFailure, gitremoterefs.CodeHTTP, http.StatusServiceUnavailable)
	}
	want := repositoryURL + " answered HTTP 503 Service Unavailable to the lookup of refs/tags/" + recordedGitHubReleaseTag
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("%v omits %q", err, want)
	}
}

func TestReleaseTagCommitRefusesATagThatNamesABlob(t *testing.T) {
	t.Parallel()
	responses := recordedGitHubReleaseTagResponses(t)
	responses.listing = gitRefListing(tagPointingAtBlobObjectID + " refs/tags/v9.0.0")
	responses.fetch = gitFetchResponseCarryingPack(readGitSmartHTTPFixture(t, tagPointingAtBlobPackPath))
	repositoryURL, client, _ := startFakeGitSmartHTTPServer(t, responses)
	commit, err := resolveReleaseTagCommitThroughGitSmartHTTP(t.Context(), client, repositoryURL, "v9.0.0")
	if !errors.Is(err, errReleaseTagTargetMustBeACommit) || commit != "" {
		t.Fatalf("lookup of a tag that names a blob: commit %q, err %v", commit, err)
	}
	if !strings.Contains(err.Error(), "refs/tags/v9.0.0 points at a blob object") {
		t.Fatalf("%v omits the blob target", err)
	}
}

func TestReleaseTagCommitReportsAClientThatFailsToStart(t *testing.T) {
	t.Parallel()
	repositoryURL, client, requests := startFakeGitSmartHTTPServer(t, recordedGitHubReleaseTagResponses(t))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := resolveReleaseTagCommitThroughGitSmartHTTP(cancelled, client, repositoryURL, recordedGitHubReleaseTag)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "start the git-remote-refs client") {
		t.Fatalf("lookup with a cancelled context: %v", err)
	}
	if listings, fetches := requests.snapshot(); len(listings) != 0 || len(fetches) != 0 {
		t.Fatalf("a client that failed to start sent ls-refs %q and fetch %q", listings, fetches)
	}
}

func TestRecordedGitHubReleaseTagCommitAgreesWithTheCommittedAttestation(t *testing.T) {
	t.Parallel()
	repositoryURL, client, _ := startFakeGitSmartHTTPServer(t, recordedGitHubReleaseTagResponses(t))
	commit, err := resolveReleaseTagCommitThroughGitSmartHTTP(t.Context(), client, repositoryURL, committedAttestationReleaseTag)
	if err != nil {
		t.Fatal(err)
	}
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, readCommittedAttestationFixture(t, committedAttestationTrustedRootPath))
	attestation := parseCommittedAttestationBundle(t, readCommittedAttestationFixture(t, committedAttestationBundlePath))
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, commit)
	if err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, committedAttestedArtifactDigest(t)); err != nil {
		t.Fatalf("the %s attestation must verify for the commit Git resolved: %v", committedAttestationReleaseTag, err)
	}
}
