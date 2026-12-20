package updater

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-github/v80/github"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
)

// The fixtures are the SHA256SUMS asset of kjanat/udm-iptv release v5.0.0-preview.13, its bundle from `gh attestation download` and the Sigstore public-good root from `gh attestation trusted-root`.
const (
	pinnedAttestationReleaseTag            = "v5.0.0-preview.13"
	pinnedAttestationTrustedRootPath       = "testdata/attestation/sigstore-public-good-trusted-root.json"
	pinnedAttestationBundlePath            = "testdata/attestation/v5.0.0-preview.13/SHA256SUMS.sigstore.json"
	pinnedAttestationArtifactDirectoryPath = "testdata/attestation/v5.0.0-preview.13"
	pinnedAttestationArtifactName          = "SHA256SUMS"
)

func readPinnedAttestationFixture(t *testing.T, path string) []byte {
	t.Helper()
	document, err := os.ReadFile(filepath.FromSlash(path))
	if err != nil {
		t.Fatal(err)
	}

	return document
}

func parsePinnedSigstoreTrustedRoot(t *testing.T, document []byte) *root.TrustedRoot {
	t.Helper()
	trustedRoot, err := root.NewTrustedRootFromJSON(document)
	if err != nil {
		t.Fatalf("parse pinned sigstore trusted root: %v", err)
	}

	return trustedRoot
}

func parsePinnedAttestationBundle(t *testing.T, document []byte) *bundle.Bundle {
	t.Helper()
	attestation, ok := parseBundle(document)
	if !ok {
		t.Fatal("pinned attestation bundle must parse")
	}

	return attestation
}

func pinnedAttestedArtifactDigest(t *testing.T) string {
	t.Helper()
	digest, err := fileDigest(filepath.FromSlash(pinnedAttestationArtifactDirectoryPath), pinnedAttestationArtifactName)
	if err != nil {
		t.Fatal(err)
	}

	return digest
}

func pinnedAttestationCandidate(owner, repository, tag string) upgradeCandidate {
	return upgradeCandidate{owner: owner, repository: repository, release: &github.RepositoryRelease{TagName: new(tag)}}
}

func verifyUnderProductionAttestationPolicy(t *testing.T, trustedMaterial root.TrustedMaterial, attestation *bundle.Bundle, candidate upgradeCandidate, digest string) error {
	t.Helper()
	verifier, policy, err := newAttestationVerifierAndPolicyFromTrustedMaterial(trustedMaterial, candidate, digest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(attestation, policy); err != nil {
		return fmt.Errorf("verify pinned attestation: %w", err)
	}

	return nil
}

func decodeJSONObjectFields(t *testing.T, document []byte, field string) map[string]json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(document, &object); err != nil {
		t.Fatal(err)
	}
	if _, present := object[field]; !present {
		t.Fatalf("fixture has no %q field", field)
	}

	return object
}

func jsonObjectField(t *testing.T, document []byte, field string) json.RawMessage {
	t.Helper()

	return decodeJSONObjectFields(t, document, field)[field]
}

func replaceJSONObjectField(t *testing.T, document []byte, field string, replacement json.RawMessage) []byte {
	t.Helper()
	object := decodeJSONObjectFields(t, document, field)
	object[field] = replacement
	rewritten, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}

	return rewritten
}

func TestPinnedReleaseAttestationVerifiesUnderProductionPolicy(t *testing.T) {
	t.Parallel()
	trustedRoot := parsePinnedSigstoreTrustedRoot(t, readPinnedAttestationFixture(t, pinnedAttestationTrustedRootPath))
	attestation := parsePinnedAttestationBundle(t, readPinnedAttestationFixture(t, pinnedAttestationBundlePath))
	candidate := pinnedAttestationCandidate("kjanat", "udm-iptv", pinnedAttestationReleaseTag)
	if err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, pinnedAttestedArtifactDigest(t)); err != nil {
		t.Fatalf("the %s attestation of %s must verify: %v", pinnedAttestationReleaseTag, pinnedAttestationArtifactName, err)
	}
}

func TestPinnedReleaseAttestationRejectsTamperedArtifactDigest(t *testing.T) {
	t.Parallel()
	trustedRoot := parsePinnedSigstoreTrustedRoot(t, readPinnedAttestationFixture(t, pinnedAttestationTrustedRootPath))
	attestation := parsePinnedAttestationBundle(t, readPinnedAttestationFixture(t, pinnedAttestationBundlePath))
	candidate := pinnedAttestationCandidate("kjanat", "udm-iptv", pinnedAttestationReleaseTag)
	digest := pinnedAttestedArtifactDigest(t)
	flipped := "0"
	if strings.HasSuffix(digest, "0") {
		flipped = "1"
	}
	tampered := digest[:len(digest)-1] + flipped
	if err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, tampered); err == nil {
		t.Fatalf("the attestation for sha256:%s must not cover sha256:%s", digest, tampered)
	}
}

func TestPinnedReleaseAttestationRejectsForeignSignerIdentity(t *testing.T) {
	t.Parallel()
	trustedRoot := parsePinnedSigstoreTrustedRoot(t, readPinnedAttestationFixture(t, pinnedAttestationTrustedRootPath))
	digest := pinnedAttestedArtifactDigest(t)
	for name, candidate := range map[string]upgradeCandidate{
		"another repository":              pinnedAttestationCandidate("sigstore", "sigstore", pinnedAttestationReleaseTag),
		"another owner of the repository": pinnedAttestationCandidate("attacker", "udm-iptv", pinnedAttestationReleaseTag),
		"another release tag":             pinnedAttestationCandidate("kjanat", "udm-iptv", "v5.0.0-preview.12"),
	} {
		attestation := parsePinnedAttestationBundle(t, readPinnedAttestationFixture(t, pinnedAttestationBundlePath))
		err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, digest)
		if err == nil {
			t.Fatalf("the %s attestation must not verify for %s", pinnedAttestationReleaseTag, name)
		}
		if !strings.Contains(err.Error(), "certificate identity") {
			t.Fatalf("%s must fail the certificate identity check: %v", name, err)
		}
	}
}

func TestPinnedReleaseAttestationRequiresTransparencyLogEntry(t *testing.T) {
	t.Parallel()
	trustedRoot := parsePinnedSigstoreTrustedRoot(t, readPinnedAttestationFixture(t, pinnedAttestationTrustedRootPath))
	pinnedBundle := readPinnedAttestationFixture(t, pinnedAttestationBundlePath)
	materialWithoutTransparencyLogEntry := replaceJSONObjectField(t, jsonObjectField(t, pinnedBundle, "verificationMaterial"), "tlogEntries", json.RawMessage(`[]`))
	withoutTransparencyLogEntry := replaceJSONObjectField(t, pinnedBundle, "verificationMaterial", materialWithoutTransparencyLogEntry)
	attestation := parsePinnedAttestationBundle(t, withoutTransparencyLogEntry)
	candidate := pinnedAttestationCandidate("kjanat", "udm-iptv", pinnedAttestationReleaseTag)
	err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, pinnedAttestedArtifactDigest(t))
	if err == nil {
		t.Fatal("a bundle without a transparency log entry must not verify")
	}
	if !strings.Contains(err.Error(), "log inclusion") {
		t.Fatalf("a bundle without a transparency log entry must fail the log inclusion check: %v", err)
	}
}

func TestPinnedReleaseAttestationRequiresSignedCertificateTimestamp(t *testing.T) {
	t.Parallel()
	withoutCertificateTransparencyLogs := replaceJSONObjectField(t, readPinnedAttestationFixture(t, pinnedAttestationTrustedRootPath), "ctlogs", json.RawMessage(`[]`))
	trustedRoot := parsePinnedSigstoreTrustedRoot(t, withoutCertificateTransparencyLogs)
	attestation := parsePinnedAttestationBundle(t, readPinnedAttestationFixture(t, pinnedAttestationBundlePath))
	candidate := pinnedAttestationCandidate("kjanat", "udm-iptv", pinnedAttestationReleaseTag)
	err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, pinnedAttestedArtifactDigest(t))
	if err == nil {
		t.Fatal("a certificate without a trusted signed certificate timestamp must not verify")
	}
	if !strings.Contains(err.Error(), "SCT") {
		t.Fatalf("a trusted root without CT logs must fail the signed certificate timestamp check: %v", err)
	}
}
