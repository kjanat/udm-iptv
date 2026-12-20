package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-github/v80/github"
	"github.com/klauspost/compress/snappy"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/installer"
)

const (
	fakeReleaseAssetURL          = "https://api.github.com/repos/kjanat/udm-iptv/releases/assets/1"
	fakeReleaseChecksumURL       = "https://api.github.com/repos/kjanat/udm-iptv/releases/assets/2"
	fakeAttestationBundleURL     = "https://tmaproduction.blob.core.windows.net/attestations/1/bundle.json.sn"
	fakeAttestationsPathMarker   = "/attestations/sha256:"
	attestedStandaloneAssetName  = "udm-iptv-linux-arm64"
	attestationVerifiedLine      = "Verified the release attestation of " + attestedStandaloneAssetName + ".\n"
	attestationFailedLinePrefix  = "The release attestation check of " + attestedStandaloneAssetName + " failed: "
	attestationFailedLineSuffix  = ". SHA256SUMS verified the download, so the upgrade goes on.\n"
	errFakeAttestationsTransport = fakeTransportError("connection reset by peer")
)

type fakeTransportError string

func (failure fakeTransportError) Error() string { return string(failure) }

type fakeReleaseDownloadServer struct {
	asset              []byte
	checksums          string
	attestationsStatus int
	attestationsBody   string
	attestationsFail   bool
	bundleURLStatus    int
	bundleURLBody      []byte
}

func fakeResponse(request *http.Request, status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: request}
}

func (server fakeReleaseDownloadServer) client(t *testing.T) *http.Client {
	t.Helper()

	return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case request.URL.String() == fakeReleaseAssetURL:
			return fakeResponse(request, http.StatusOK, server.asset), nil
		case request.URL.String() == fakeReleaseChecksumURL:
			return fakeResponse(request, http.StatusOK, []byte(server.checksums)), nil
		case request.URL.Host == githubAPIHost && strings.HasPrefix(request.URL.Path, "/repos/") && strings.Contains(request.URL.Path, fakeAttestationsPathMarker):
			if server.attestationsFail {
				return nil, errFakeAttestationsTransport
			}

			return fakeResponse(request, server.attestationsStatus, []byte(server.attestationsBody)), nil
		case request.URL.String() == fakeAttestationBundleURL:
			return fakeResponse(request, server.bundleURLStatus, server.bundleURLBody), nil
		default:
			t.Errorf("unexpected request %s", request.URL)

			return fakeResponse(request, http.StatusNotFound, nil), nil
		}
	})}
}

func committedAttestedAsset(t *testing.T) []byte {
	t.Helper()
	asset, err := os.ReadFile(filepath.Join(filepath.FromSlash(committedAttestationArtifactDirectoryPath), committedAttestationArtifactName))
	if err != nil {
		t.Fatal(err)
	}

	return asset
}

func checksumListingFor(asset []byte, assetName string) string {
	digest := sha256.Sum256(asset)

	return hex.EncodeToString(digest[:]) + "  " + assetName + "\n"
}

func inlineAttestationsBody(t *testing.T, bundles ...string) string {
	t.Helper()
	entries := make([]string, 0, len(bundles))
	for _, bundle := range bundles {
		entries = append(entries, `{"bundle":`+bundle+`}`)
	}

	return `{"attestations":[` + strings.Join(entries, ",") + `]}`
}

func servingTheCommittedAttestationInline(t *testing.T) fakeReleaseDownloadServer {
	t.Helper()
	asset := committedAttestedAsset(t)

	return fakeReleaseDownloadServer{
		asset:              asset,
		checksums:          checksumListingFor(asset, attestedStandaloneAssetName),
		attestationsStatus: http.StatusOK,
		attestationsBody:   inlineAttestationsBody(t, string(readCommittedAttestationBundleFixture(t))),
	}
}

func committedReleaseCandidate(client *http.Client) upgradeCandidate {
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
	candidate.client = client

	return candidate
}

func downloadTheCommittedReleaseAsset(t *testing.T, server fakeReleaseDownloadServer, candidate upgradeCandidate) (string, string, error) {
	t.Helper()
	if candidate.release == nil {
		candidate = committedReleaseCandidate(nil)
	}
	if candidate.client == nil {
		candidate.client = server.client(t)
	}
	var out bytes.Buffer
	path, err := downloadVerifiedAsset(t.Context(), candidate, t.TempDir(), attestedStandaloneAssetName, fakeReleaseAssetURL, fakeReleaseChecksumURL, 0o600, &out)

	return path, out.String(), err
}

func TestDownloadVerifiedAssetReportsAVerifiedAttestation(t *testing.T) {
	t.Parallel()
	inline := servingTheCommittedAttestationInline(t)
	addressed := inline
	addressed.attestationsBody = `{"attestations":[{"bundle_url":"` + fakeAttestationBundleURL + `"}]}`
	addressed.bundleURLStatus = http.StatusOK
	addressed.bundleURLBody = snappy.Encode(nil, readCommittedAttestationBundleFixture(t))
	for name, server := range map[string]fakeReleaseDownloadServer{"an inline bundle": inline, "a Snappy bundle behind bundle_url": addressed} {
		path, output, err := downloadTheCommittedReleaseAsset(t, server, committedReleaseCandidate(nil))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if filepath.Base(path) != attestedStandaloneAssetName || output != attestationVerifiedLine {
			t.Fatalf("%s: path %q, output %q", name, path, output)
		}
	}
}

func TestDownloadVerifiedAssetFailsOpenOnEachAttestationFailure(t *testing.T) {
	t.Parallel()
	committed := servingTheCommittedAttestationInline(t)
	withAttestations := func(status int, body string) fakeReleaseDownloadServer {
		server := committed
		server.attestationsStatus, server.attestationsBody = status, body

		return server
	}
	unreachableBundleURL := withAttestations(http.StatusOK, `{"attestations":[{"bundle_url":"`+fakeAttestationBundleURL+`"}]}`)
	unreachableBundleURL.bundleURLStatus = http.StatusForbidden
	transportFailure := committed
	transportFailure.attestationsFail = true
	withoutTagCommit := committedReleaseCandidate(nil)
	withoutTagCommit.releaseTagCommit = ""
	withoutTagCommit.releaseTagCommitLookupFailure = errReleaseTagLookupFailed
	for name, test := range map[string]struct {
		server    fakeReleaseDownloadServer
		candidate upgradeCandidate
		reason    string
	}{
		"an API error":                       {server: withAttestations(http.StatusInternalServerError, `{}`), reason: errAttestationRequest.Error()},
		"an API transport failure":           {server: transportFailure, reason: errFakeAttestationsTransport.Error()},
		"an API answer that is no JSON":      {server: withAttestations(http.StatusOK, `{`), reason: "decode attestations"},
		"an empty attestation list":          {server: withAttestations(http.StatusOK, `{"attestations":[]}`), reason: errNoAttestation.Error()},
		"a bundle that fails to parse":       {server: withAttestations(http.StatusOK, inlineAttestationsBody(t, unusableBundle)), reason: errAttestationBundleUnreadable.Error()},
		"an attestation without a bundle":    {server: withAttestations(http.StatusOK, `{"attestations":[{}]}`), reason: errAttestationBundleUnreadable.Error()},
		"a bundle_url that answers 403":      {server: unreachableBundleURL, reason: errAttestationRequest.Error()},
		"a failing identity check":           {server: committed, candidate: committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, previousGitHubReleaseTagCommit), reason: errFulcioSignerIdentityMismatch.Error()},
		"another repository":                 {server: committed, candidate: committedAttestationCandidate("sigstore", "sigstore", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit), reason: errFulcioSignerIdentityMismatch.Error()},
		"an unresolved release tag commit":   {server: committed, candidate: withoutTagCommit, reason: errReleaseTagLookupFailed.Error()},
		"a valid bundle beside a broken one": {server: withAttestations(http.StatusOK, inlineAttestationsBody(t, unusableBundle, string(readCommittedAttestationBundleFixture(t))))},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path, output, err := downloadTheCommittedReleaseAsset(t, test.server, test.candidate)
			if err != nil || filepath.Base(path) != attestedStandaloneAssetName {
				t.Fatalf("the download must go on with the checksum: path %q, err %v", path, err)
			}
			if test.reason == "" {
				if output != attestationVerifiedLine {
					t.Fatalf("output = %q, want %q", output, attestationVerifiedLine)
				}

				return
			}
			if !strings.HasPrefix(output, attestationFailedLinePrefix) || !strings.HasSuffix(output, attestationFailedLineSuffix) || strings.Count(output, "\n") != 1 || !strings.Contains(output, test.reason) {
				t.Fatalf("output = %q, want one line naming %q", output, test.reason)
			}
		})
	}
}

func TestDownloadVerifiedAssetFailsOnTheChecksumDespiteAValidAttestation(t *testing.T) {
	t.Parallel()
	mismatch := servingTheCommittedAttestationInline(t)
	mismatch.checksums = checksumListingFor([]byte("another binary"), attestedStandaloneAssetName)
	missing := servingTheCommittedAttestationInline(t)
	missing.checksums = checksumListingFor(missing.asset, "udm-iptv-linux-amd64")
	for name, test := range map[string]struct {
		server fakeReleaseDownloadServer
		want   error
	}{
		"a mismatched checksum": {mismatch, errChecksumMismatch},
		"a missing entry":       {missing, errChecksumEntryMissing},
	} {
		path, output, err := downloadTheCommittedReleaseAsset(t, test.server, committedReleaseCandidate(nil))
		if !errors.Is(err, test.want) || path != "" || output != "" {
			t.Fatalf("%s: path %q, output %q, err %v", name, path, output, err)
		}
	}
}

func TestReleaseAttestationFailsOpenOnAnUnusableEmbeddedTrustedRoot(t *testing.T) {
	t.Parallel()
	server := servingTheCommittedAttestationInline(t)
	directory := t.TempDir()
	assetPath := filepath.Join(directory, attestedStandaloneAssetName)
	if err := atomicfile.Write(assetPath, server.asset, 0o600); err != nil {
		t.Fatal(err)
	}
	expired := trustedRootDocumentWith(t, func(document map[string]any) {
		for _, authority := range jsonArrayIn(document["certificateAuthorities"]) {
			jsonObjectIn(authority)["validFor"] = map[string]any{"start": "2021-03-07T03:20:29Z", "end": "2022-12-31T23:59:59Z"}
		}
	})
	for name, test := range map[string]struct {
		trustedRoot []byte
		want        error
	}{
		"an expired trusted root":    {expired, errFulcioLeafCertificateUntrusted},
		"an unreadable trusted root": {[]byte("{"), errSigstoreTrustedRootUnreadable},
	} {
		err := verifyReleaseAttestation(t.Context(), committedReleaseCandidate(server.client(t)), assetPath, test.trustedRoot)
		if !errors.Is(err, test.want) {
			t.Fatalf("%s: %v", name, err)
		}
		var out bytes.Buffer
		if err := reportReleaseAttestationVerification(&out, attestedStandaloneAssetName, err); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.String(), attestationFailedLinePrefix) || !strings.HasSuffix(out.String(), attestationFailedLineSuffix) || strings.Count(out.String(), "\n") != 1 {
			t.Fatalf("%s: output = %q", name, out.String())
		}
	}
	if err := reportReleaseAttestationVerification(failingWriter{}, attestedStandaloneAssetName, nil); err == nil {
		t.Fatal("a failing progress writer must fail the report")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errFakeAttestationsTransport }

func TestPackageUpgradeDownloadsThroughTheVerifyingFetcher(t *testing.T) {
	t.Parallel()
	asset := committedAttestedAsset(t)
	server := fakeReleaseDownloadServer{
		asset:              asset,
		checksums:          checksumListingFor(asset, packageAssetName()),
		attestationsStatus: http.StatusOK,
		attestationsBody:   inlineAttestationsBody(t, string(readCommittedAttestationBundleFixture(t))),
	}
	release := &github.RepositoryRelease{TagName: new(committedAttestationReleaseTag), Assets: []*github.ReleaseAsset{
		{Name: new(packageAssetName()), URL: new(fakeReleaseAssetURL)},
		{Name: new("SHA256SUMS"), URL: new(fakeReleaseChecksumURL)},
	}}
	candidate := committedReleaseCandidate(server.client(t))
	candidate.release, candidate.version = release, "5.0.0-preview.13"
	installed := ""
	var out bytes.Buffer
	upgrader := &Upgrader{
		Version: "5.0.0-preview.12", StateDir: "/data/udm-iptv", Out: &out, Err: io.Discard,
		installed:      func(string) bool { return true },
		proxyPreflight: reportNoCompetingMulticastProxy,
		resolve: func(context.Context, UpgradeOptions, releaseChannel) (upgradeCandidate, error) {
			return candidate, nil
		},
		packages: packageCommands{
			record: func(context.Context) (installer.PackageRecord, error) {
				return installer.PackageRecord{Status: "installed", Version: "5.0.0~preview.12"}, nil
			},
			install: func(_ context.Context, packagePath string, _ bool, _, _ io.Writer) error {
				installed = filepath.Base(packagePath)

				return nil
			},
		},
	}
	if err := upgrader.Upgrade(t.Context(), UpgradeOptions{}); err != nil {
		t.Fatal(err)
	}
	if installed != packageAssetName() || !strings.Contains(out.String(), "Verified the release attestation of "+packageAssetName()+".\n") {
		t.Fatalf("installed %q, output %q", installed, out.String())
	}
}

func TestDownloadVerifiedAssetFailsWhenTheAttestationLineFailsToWrite(t *testing.T) {
	t.Parallel()
	server := servingTheCommittedAttestationInline(t)
	_, err := downloadVerifiedAsset(t.Context(), committedReleaseCandidate(server.client(t)), t.TempDir(), attestedStandaloneAssetName, fakeReleaseAssetURL, fakeReleaseChecksumURL, 0o600, failingWriter{})
	if !errors.Is(err, errFakeAttestationsTransport) {
		t.Fatalf("a failing progress writer: %v", err)
	}
	if err := verifyReleaseAttestation(t.Context(), committedReleaseCandidate(server.client(t)), filepath.Join(t.TempDir(), attestedStandaloneAssetName), embeddedSigstorePublicGoodTrustedRootDocument); err == nil {
		t.Fatal("a missing download must fail the attestation check")
	}
}

func releaseResolutionClient(t *testing.T, gitSmartHTTPStatus int) *http.Client {
	t.Helper()
	fake := &fakeGitSmartHTTPServer{t: t, responses: recordedGitHubReleaseTagResponses(t), requests: &fakeGitSmartHTTPServerRequests{}}
	fake.responses.discoveryStatus = gitSmartHTTPStatus

	return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case request.URL.Host == githubAPIHost && request.URL.Path == "/repos/kjanat/udm-iptv/releases/tags/"+recordedGitHubReleaseTag:
			return fakeResponse(request, http.StatusOK, []byte(`{"tag_name":"`+recordedGitHubReleaseTag+`"}`)), nil
		case request.URL.Host == "github.com":
			recorder := httptest.NewRecorder()
			fake.ServeHTTP(recorder, request)

			return recorder.Result(), nil
		default:
			return fakeResponse(request, http.StatusNotFound, []byte(`{"message":"Not Found"}`)), nil
		}
	})}
}

func TestResolveUpgradeAttachesTheReleaseTagCommitOrItsLookupFailure(t *testing.T) {
	t.Parallel()
	resolved, err := resolveUpgradeThroughHTTPClient(t.Context(), releaseResolutionClient(t, 0), "kjanat", "udm-iptv", recordedGitHubReleaseTag, stableChannel)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.releaseTagCommit != recordedGitHubReleaseTagCommit || resolved.releaseTagCommitLookupFailure != nil || resolved.version != "5.0.0-preview.13" {
		t.Fatalf("resolved %+v", resolved)
	}
	unresolved, err := resolveUpgradeThroughHTTPClient(t.Context(), releaseResolutionClient(t, http.StatusServiceUnavailable), "kjanat", "udm-iptv", recordedGitHubReleaseTag, stableChannel)
	if err != nil {
		t.Fatalf("a failed tag lookup must leave the upgrade to the checksum: %v", err)
	}
	if unresolved.releaseTagCommit != "" || !errors.Is(unresolved.releaseTagCommitLookupFailure, errReleaseTagLookupFailed) {
		t.Fatalf("unresolved %+v", unresolved)
	}
	if _, err := resolveUpgradeThroughHTTPClient(t.Context(), releaseResolutionClient(t, 0), "kjanat", "udm-iptv", "v9.9.9", stableChannel); err == nil {
		t.Fatal("a release GitHub answers 404 for must fail")
	}
}

func TestResolveUpgradeStopsAtBadInputsAndACancelledContext(t *testing.T) {
	t.Parallel()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := atomicfile.Write(tokenFile, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, test := range map[string]struct {
		cancelled bool
		options   UpgradeOptions
		want      error
	}{
		"an invalid repository":          {false, UpgradeOptions{Repository: "kjanat"}, errInvalidRepository},
		"a missing token file":           {false, UpgradeOptions{Repository: "kjanat/udm-iptv", TokenFile: filepath.Join(t.TempDir(), "missing")}, os.ErrNotExist},
		"a cancelled context":            {true, UpgradeOptions{Repository: "kjanat/udm-iptv"}, context.Canceled},
		"a cancelled context with token": {true, UpgradeOptions{Repository: "kjanat/udm-iptv", TokenFile: tokenFile}, context.Canceled},
	} {
		ctx := t.Context()
		if test.cancelled {
			ctx = cancelled
		}
		if _, err := resolveUpgrade(ctx, test.options, stableChannel); !errors.Is(err, test.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
