package updater

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
)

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
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, embeddedSigstorePublicGoodTrustedRootDocument)
	attestation := parseCommittedAttestationBundle(t, readCommittedAttestationBundleFixture(t))
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
	if err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, committedAttestedArtifactDigest(t)); err != nil {
		t.Fatalf("the %s attestation of %s must verify: %v", committedAttestationReleaseTag, committedAttestationArtifactName, err)
	}
}

func TestCommittedReleaseAttestationRejectsTamperedArtifactDigest(t *testing.T) {
	t.Parallel()
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, embeddedSigstorePublicGoodTrustedRootDocument)
	attestation := parseCommittedAttestationBundle(t, readCommittedAttestationBundleFixture(t))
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
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, embeddedSigstorePublicGoodTrustedRootDocument)
	digest := committedAttestedArtifactDigest(t)
	for name, candidate := range map[string]upgradeCandidate{
		"another repository":              committedAttestationCandidate("sigstore", "sigstore", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit),
		"another owner of the repository": committedAttestationCandidate("attacker", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit),
		"another release tag":             committedAttestationCandidate("kjanat", "udm-iptv", "v5.0.0-preview.12", recordedGitHubReleaseTagCommit),
		"another commit than the tag's":   committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, previousGitHubReleaseTagCommit),
	} {
		attestation := parseCommittedAttestationBundle(t, readCommittedAttestationBundleFixture(t))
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
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, embeddedSigstorePublicGoodTrustedRootDocument)
	committedBundle := readCommittedAttestationBundleFixture(t)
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
	withoutCertificateTransparencyLogs := replaceJSONObjectField(t, embeddedSigstorePublicGoodTrustedRootDocument, "ctlogs", json.RawMessage(`[]`))
	trustedRoot := parseCommittedSigstoreTrustedRoot(t, withoutCertificateTransparencyLogs)
	attestation := parseCommittedAttestationBundle(t, readCommittedAttestationBundleFixture(t))
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
	err := verifyUnderProductionAttestationPolicy(t, trustedRoot, attestation, candidate, committedAttestedArtifactDigest(t))
	if err == nil {
		t.Fatal("a certificate without a trusted signed certificate timestamp must not verify")
	}
	if !strings.Contains(err.Error(), "SCT") {
		t.Fatalf("a trusted root without CT logs must fail the signed certificate timestamp check: %v", err)
	}
}

type sigstoreGoComparisonCase struct {
	bundle      func(t *testing.T) []byte
	trustedRoot func(t *testing.T) []byte
	candidate   upgradeCandidate
	digest      func(t *testing.T) string
	accepted    bool
}

func committedBundleDocumentWith(tamper func(t *testing.T, bundle *sigstoreAttestationBundle)) func(t *testing.T) []byte {
	return func(t *testing.T) []byte {
		t.Helper()
		bundle := parseCommittedAttestationBundleForVerification(t)
		tamper(t, bundle)
		document, err := json.Marshal(bundle)
		if err != nil {
			t.Fatal(err)
		}

		return document
	}
}

func sigstoreGoComparisonCases() map[string]sigstoreGoComparisonCase {
	tamperCases := committedAttestationTamperCases()
	bundleTamper := func(name string) func(t *testing.T) []byte {
		return committedBundleDocumentWith(tamperCases[name].tamperBundle)
	}

	return map[string]sigstoreGoComparisonCase{
		"the committed attestation re-encoded": {
			bundle:   committedBundleDocumentWith(func(*testing.T, *sigstoreAttestationBundle) {}),
			accepted: true,
		},
		"the committed attestation as published": {
			bundle: func(t *testing.T) []byte {
				t.Helper()
				return readCommittedAttestationBundleFixture(t)
			},
			accepted: true,
		},
		"another subject digest":                                      {digest: tamperCases["another subject digest"].digest},
		"a flipped DSSE signature byte":                               {bundle: bundleTamper("a flipped DSSE signature byte")},
		"a wrong inclusion proof hash":                                {bundle: bundleTamper("a wrong inclusion proof hash")},
		"a bad checkpoint signature":                                  {bundle: bundleTamper("a bad checkpoint signature")},
		"an integrated time outside the signed entry timestamp":       {bundle: bundleTamper("an integrated time outside the signed entry timestamp")},
		"a transparency log entry without its signed entry timestamp": {bundle: bundleTamper("a transparency log entry without its signed entry timestamp")},
		"no transparency log entry":                                   {bundle: bundleTamper("no transparency log entry")},
		"a payload type other than in-toto":                           {bundle: bundleTamper("a payload type other than in-toto")},
		"two DSSE signatures":                                         {bundle: bundleTamper("two DSSE signatures")},
		"a trusted root without its CT logs": {trustedRoot: func(t *testing.T) []byte {
			t.Helper()
			return trustedRootDocumentWith(t, func(document map[string]any) { document["ctlogs"] = []any{} })
		}},
		"a trusted root without its Rekor log": {trustedRoot: func(t *testing.T) []byte {
			t.Helper()
			return trustedRootDocumentWith(t, func(document map[string]any) { document["tlogs"] = []any{} })
		}},
		"a leaf from an untrusted certificate authority": {trustedRoot: func(t *testing.T) []byte {
			t.Helper()
			authority := newTestCertificateAuthority(t)
			return trustedRootDocumentWith(t, func(document map[string]any) {
				document["certificateAuthorities"] = []any{map[string]any{
					"subject":   map[string]any{"organization": "test", "commonName": "test"},
					"uri":       "https://fulcio.example.com",
					"certChain": map[string]any{"certificates": []any{map[string]any{"rawBytes": base64.StdEncoding.EncodeToString(authority.certificate.Raw)}}},
					"validFor":  map[string]any{"start": "2020-01-01T00:00:00Z"},
				}}
			})
		}},
		"another tag in the workflow identity": {candidate: tamperCases["another tag in the workflow identity"].candidate},
		"another source repository digest":     {candidate: tamperCases["another source repository digest"].candidate},
		"another repository":                   {candidate: tamperCases["another repository"].candidate},
		"another owner of the repository":      {candidate: tamperCases["another owner of the repository"].candidate},
	}
}

func TestSigstoreGoAndTheInRepositoryVerifierAgreeOnEveryCommittedAttestationCase(t *testing.T) {
	t.Parallel()
	for name, comparison := range sigstoreGoComparisonCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bundleDocument := readCommittedAttestationBundleFixture(t)
			if comparison.bundle != nil {
				bundleDocument = comparison.bundle(t)
			}
			trustedRootDocument := embeddedSigstorePublicGoodTrustedRootDocument
			if comparison.trustedRoot != nil {
				trustedRootDocument = comparison.trustedRoot(t)
			}
			candidate := comparison.candidate
			if candidate.release == nil {
				candidate = committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
			}
			digest := committedAttestedArtifactDigest(t)
			if comparison.digest != nil {
				digest = comparison.digest(t)
			}
			sigstoreGoVerdict := verifyUnderProductionAttestationPolicy(t, parseCommittedSigstoreTrustedRoot(t, trustedRootDocument), parseCommittedAttestationBundle(t, bundleDocument), candidate, digest)
			inRepositoryBundle, err := parseSigstoreAttestationBundle(bundleDocument)
			if err != nil {
				t.Fatal(err)
			}
			inRepositoryTrustedRoot, err := parseSigstoreTrustedRoot(trustedRootDocument)
			if err != nil {
				t.Fatal(err)
			}
			inRepositoryVerdict := verifyGitHubReleaseAttestationBundle(inRepositoryBundle, inRepositoryTrustedRoot, expectationForTheCommittedAttestation(t, candidate, digest))
			if (sigstoreGoVerdict == nil) != comparison.accepted || (inRepositoryVerdict == nil) != comparison.accepted {
				t.Fatalf("accepted=%t: sigstore-go verdict %v, in-repository verdict %v", comparison.accepted, sigstoreGoVerdict, inRepositoryVerdict)
			}
		})
	}
}
