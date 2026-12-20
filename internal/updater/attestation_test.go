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
	committedAttestationReleaseTag            = "v5.0.0-preview.13"
	committedAttestationTrustedRootPath       = "testdata/attestation/sigstore-public-good-trusted-root.json"
	committedAttestationBundlePath            = "testdata/attestation/v5.0.0-preview.13/SHA256SUMS.sigstore.json"
	committedAttestationArtifactDirectoryPath = "testdata/attestation/v5.0.0-preview.13"
	committedAttestationArtifactName          = "SHA256SUMS"
)

func readCommittedAttestationFixture(t *testing.T, path string) []byte {
	t.Helper()
	document, err := os.ReadFile(filepath.FromSlash(path))
	if err != nil {
		t.Fatal(err)
	}

	return document
}

func parseCommittedSigstoreTrustedRoot(t *testing.T, document []byte) *root.TrustedRoot {
	t.Helper()
	trustedRoot, err := root.NewTrustedRootFromJSON(document)
	if err != nil {
		t.Fatalf("parse committed sigstore trusted root: %v", err)
	}

	return trustedRoot
}

func parseCommittedAttestationBundle(t *testing.T, document []byte) *bundle.Bundle {
	t.Helper()
	attestation, ok := parseBundle(document)
	if !ok {
		t.Fatal("committed attestation bundle must parse")
	}

	return attestation
}

func committedAttestedArtifactDigest(t *testing.T) string {
	t.Helper()
	digest, err := fileDigest(filepath.FromSlash(committedAttestationArtifactDirectoryPath), committedAttestationArtifactName)
	if err != nil {
		t.Fatal(err)
	}

	return digest
}

func committedAttestationCandidate(owner, repository, tag, releaseTagCommit string) upgradeCandidate {
	return upgradeCandidate{owner: owner, repository: repository, release: &github.RepositoryRelease{TagName: new(tag)}, releaseTagCommit: releaseTagCommit}
}

func verifyUnderProductionAttestationPolicy(t *testing.T, trustedMaterial root.TrustedMaterial, attestation *bundle.Bundle, candidate upgradeCandidate, digest string) error {
	t.Helper()
	verifier, policy, err := newAttestationVerifierAndPolicyFromTrustedMaterial(trustedMaterial, candidate, digest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(attestation, policy); err != nil {
		return fmt.Errorf("verify committed attestation: %w", err)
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

func TestCommittedReleaseAttestationVerifiesUnderProductionPolicy(t *testing.T) {
	t.Parallel()
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, readCommittedAttestationFixture(t, committedAttestationTrustedRootPath))
	attestation := parseCommittedAttestationBundle(t, readCommittedAttestationFixture(t, committedAttestationBundlePath))
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
	if err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, committedAttestedArtifactDigest(t)); err != nil {
		t.Fatalf("the %s attestation of %s must verify: %v", committedAttestationReleaseTag, committedAttestationArtifactName, err)
	}
}

func TestCommittedReleaseAttestationRejectsTamperedArtifactDigest(t *testing.T) {
	t.Parallel()
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, readCommittedAttestationFixture(t, committedAttestationTrustedRootPath))
	attestation := parseCommittedAttestationBundle(t, readCommittedAttestationFixture(t, committedAttestationBundlePath))
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
	digest := committedAttestedArtifactDigest(t)
	flipped := "0"
	if strings.HasSuffix(digest, "0") {
		flipped = "1"
	}
	tampered := digest[:len(digest)-1] + flipped
	if err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, tampered); err == nil {
		t.Fatalf("the attestation for sha256:%s must not cover sha256:%s", digest, tampered)
	}
}

func TestCommittedReleaseAttestationRejectsForeignSignerIdentity(t *testing.T) {
	t.Parallel()
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, readCommittedAttestationFixture(t, committedAttestationTrustedRootPath))
	digest := committedAttestedArtifactDigest(t)
	for name, candidate := range map[string]upgradeCandidate{
		"another repository":              committedAttestationCandidate("sigstore", "sigstore", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit),
		"another owner of the repository": committedAttestationCandidate("attacker", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit),
		"another release tag":             committedAttestationCandidate("kjanat", "udm-iptv", "v5.0.0-preview.12", recordedGitHubReleaseTagCommit),
		"another commit than the tag's":   committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, previousGitHubReleaseTagCommit),
	} {
		attestation := parseCommittedAttestationBundle(t, readCommittedAttestationFixture(t, committedAttestationBundlePath))
		err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, digest)
		if err == nil {
			t.Fatalf("the %s attestation must not verify for %s", committedAttestationReleaseTag, name)
		}
		if !strings.Contains(err.Error(), "certificate identity") {
			t.Fatalf("%s must fail the certificate identity check: %v", name, err)
		}
	}
}

func TestCommittedReleaseAttestationRequiresTransparencyLogEntry(t *testing.T) {
	t.Parallel()
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, readCommittedAttestationFixture(t, committedAttestationTrustedRootPath))
	committedBundle := readCommittedAttestationFixture(t, committedAttestationBundlePath)
	materialWithoutTransparencyLogEntry := replaceJSONObjectField(t, jsonObjectField(t, committedBundle, "verificationMaterial"), "tlogEntries", json.RawMessage(`[]`))
	withoutTransparencyLogEntry := replaceJSONObjectField(t, committedBundle, "verificationMaterial", materialWithoutTransparencyLogEntry)
	attestation := parseCommittedAttestationBundle(t, withoutTransparencyLogEntry)
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
	err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, committedAttestedArtifactDigest(t))
	if err == nil {
		t.Fatal("a bundle without a transparency log entry must not verify")
	}
	if !strings.Contains(err.Error(), "log inclusion") {
		t.Fatalf("a bundle without a transparency log entry must fail the log inclusion check: %v", err)
	}
}

func TestCommittedReleaseAttestationRequiresSignedCertificateTimestamp(t *testing.T) {
	t.Parallel()
	withoutCertificateTransparencyLogs := replaceJSONObjectField(t, readCommittedAttestationFixture(t, committedAttestationTrustedRootPath), "ctlogs", json.RawMessage(`[]`))
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, withoutCertificateTransparencyLogs)
	attestation := parseCommittedAttestationBundle(t, readCommittedAttestationFixture(t, committedAttestationBundlePath))
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
	err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, committedAttestedArtifactDigest(t))
	if err == nil {
		t.Fatal("a certificate without a trusted signed certificate timestamp must not verify")
	}
	if !strings.Contains(err.Error(), "SCT") {
		t.Fatalf("a trusted root without CT logs must fail the signed certificate timestamp check: %v", err)
	}
}
