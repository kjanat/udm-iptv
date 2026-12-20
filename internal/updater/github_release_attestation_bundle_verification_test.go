package updater

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"math"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v80/github"
)

// The fixtures are the SHA256SUMS asset of kjanat/udm-iptv release v5.0.0-preview.13 and its bundle from `gh attestation download`.
const (
	committedAttestationReleaseTag            = "v5.0.0-preview.13"
	committedAttestationBundlePath            = "testdata/attestation/v5.0.0-preview.13/SHA256SUMS.sigstore.json"
	committedAttestationArtifactDirectoryPath = "testdata/attestation/v5.0.0-preview.13"
	committedAttestationArtifactName          = "SHA256SUMS"
)

func readCommittedAttestationBundleFixture(t *testing.T) []byte {
	t.Helper()
	document, err := os.ReadFile(filepath.FromSlash(committedAttestationBundlePath))
	if err != nil {
		t.Fatal(err)
	}

	return document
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

func parseCommittedAttestationBundleForVerification(t *testing.T) *sigstoreAttestationBundle {
	t.Helper()
	bundle, err := parseSigstoreAttestationBundle(readCommittedAttestationBundleFixture(t))
	if err != nil {
		t.Fatalf("the committed attestation bundle must parse: %v", err)
	}

	return bundle
}

func parseEmbeddedTrustedRootForVerification(t *testing.T) sigstoreTrustedRoot {
	t.Helper()
	trustedRoot, err := parseSigstoreTrustedRoot(embeddedSigstorePublicGoodTrustedRootDocument)
	if err != nil {
		t.Fatalf("the embedded Sigstore trusted root must parse: %v", err)
	}

	return trustedRoot
}

func expectationForTheCommittedAttestation(t *testing.T, candidate upgradeCandidate, digest string) githubReleaseAttestationExpectation {
	t.Helper()
	expectation, err := expectedGitHubReleaseAttestation(candidate, digest)
	if err != nil {
		t.Fatal(err)
	}

	return expectation
}

func expectationOfTheCommittedRelease(t *testing.T) githubReleaseAttestationExpectation {
	t.Helper()

	return expectationForTheCommittedAttestation(t, committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit), committedAttestedArtifactDigest(t))
}

func flipLastByteOfStandardBase64(t *testing.T, encoded string) string {
	t.Helper()
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	decoded[len(decoded)-1] ^= 0x01

	return base64.StdEncoding.EncodeToString(decoded)
}

func flipLastHexDigit(digest string) string {
	flipped := "0"
	if strings.HasSuffix(digest, "0") {
		flipped = "1"
	}

	return digest[:len(digest)-1] + flipped
}

func checkpointWithFlippedSignatureByte(t *testing.T, envelope string) string {
	t.Helper()
	lines := strings.Split(envelope, "\n")
	for index, line := range lines {
		signatureLine, found := strings.CutPrefix(line, signedNoteSignaturePrefix)
		if !found {
			continue
		}
		name, signature, _ := strings.Cut(signatureLine, " ")
		lines[index] = signedNoteSignaturePrefix + name + " " + flipLastByteOfStandardBase64(t, signature)

		return strings.Join(lines, "\n")
	}
	t.Fatal("the committed checkpoint has no signature line")

	return ""
}

type testCertificateAuthority struct {
	certificate *x509.Certificate
	privateKey  *ecdsa.PrivateKey
}

func newTestCertificateAuthority(t *testing.T) testCertificateAuthority {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test certificate authority"},
		NotBefore:             time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2040, time.January, 1, 0, 0, 0, 0, time.UTC),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return testCertificateAuthority{certificate: certificate, privateKey: privateKey}
}

func derUTF8String(t *testing.T, value string) []byte {
	t.Helper()
	encoded, err := asn1.MarshalWithParams(value, "utf8")
	if err != nil {
		t.Fatal(err)
	}

	return encoded
}

type testFulcioLeafCertificateContent struct {
	subjectAlternativeNames []string
	emailAddresses          []string
	extensions              []pkix.Extension
}

func (authority testCertificateAuthority) issueTestFulcioLeafCertificate(t *testing.T, content testFulcioLeafCertificateContent) *x509.Certificate {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:    big.NewInt(2),
		NotBefore:       time.Date(2026, time.October, 22, 0, 0, 0, 0, time.UTC),
		NotAfter:        time.Date(2026, time.October, 22, 0, 10, 0, 0, time.UTC),
		KeyUsage:        x509.KeyUsageDigitalSignature,
		ExtKeyUsage:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		EmailAddresses:  content.emailAddresses,
		ExtraExtensions: content.extensions,
	}
	for _, subjectAlternativeName := range content.subjectAlternativeNames {
		parsed, err := url.Parse(subjectAlternativeName)
		if err != nil {
			t.Fatal(err)
		}
		template.URIs = append(template.URIs, parsed)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, authority.certificate, &privateKey.PublicKey, authority.privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return certificate
}

const committedReleaseWorkflowSubjectAlternativeName = "https://github.com/kjanat/udm-iptv/.github/workflows/release.yml@refs/tags/" + committedAttestationReleaseTag

func fulcioGitHubWorkflowExtensions(t *testing.T, issuer, sourceRepositoryURI, sourceRepositoryDigest string) []pkix.Extension {
	t.Helper()

	return []pkix.Extension{
		{Id: fulcioIssuerV2ExtensionOID, Value: derUTF8String(t, issuer)},
		{Id: fulcioSourceRepositoryURIExtensionOID, Value: derUTF8String(t, sourceRepositoryURI)},
		{Id: fulcioSourceRepositoryDigestExtensionOID, Value: derUTF8String(t, sourceRepositoryDigest)},
	}
}

func TestGitHubReleaseAttestationVerifierAcceptsTheCommittedReleaseAttestation(t *testing.T) {
	t.Parallel()
	bundle := parseCommittedAttestationBundleForVerification(t)
	if err := verifyGitHubReleaseAttestationBundle(bundle, parseEmbeddedTrustedRootForVerification(t), expectationOfTheCommittedRelease(t)); err != nil {
		t.Fatalf("the %s attestation of %s must verify: %v", committedAttestationReleaseTag, committedAttestationArtifactName, err)
	}
}

type attestationBundleTamperCase struct {
	tamperBundle      func(t *testing.T, bundle *sigstoreAttestationBundle)
	tamperTrustedRoot func(t *testing.T, trustedRoot *sigstoreTrustedRoot)
	candidate         upgradeCandidate
	digest            func(t *testing.T) string
	want              error
}

func bundleTamperCase(want error, tamper func(t *testing.T, bundle *sigstoreAttestationBundle)) attestationBundleTamperCase {
	return attestationBundleTamperCase{tamperBundle: tamper, want: want}
}

func trustedRootTamperCase(want error, tamper func(t *testing.T, trustedRoot *sigstoreTrustedRoot)) attestationBundleTamperCase {
	return attestationBundleTamperCase{tamperTrustedRoot: tamper, want: want}
}

func identityTamperCase(owner, repository, tag, releaseTagCommit string) attestationBundleTamperCase {
	return attestationBundleTamperCase{candidate: committedAttestationCandidate(owner, repository, tag, releaseTagCommit), want: errFulcioSignerIdentityMismatch}
}

func committedEnvelopeAndCertificateTamperCases() map[string]attestationBundleTamperCase {
	return map[string]attestationBundleTamperCase{
		"another subject digest": {
			digest: func(t *testing.T) string { t.Helper(); return flipLastHexDigit(committedAttestedArtifactDigest(t)) },
			want:   errInTotoStatementSubjectDigestMismatch,
		},
		"a flipped DSSE signature byte": bundleTamperCase(errDSSEEnvelopeSignatureInvalid, func(t *testing.T, bundle *sigstoreAttestationBundle) {
			t.Helper()
			bundle.DSSEEnvelope.Signatures[0].Sig = flipLastByteOfStandardBase64(t, bundle.DSSEEnvelope.Signatures[0].Sig)
		}),
		"a payload type other than in-toto": bundleTamperCase(errDSSEPayloadTypeUnexpected, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.DSSEEnvelope.PayloadType = "text/plain"
		}),
		"two DSSE signatures": bundleTamperCase(errDSSEEnvelopeSignatureCount, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.DSSEEnvelope.Signatures = append(bundle.DSSEEnvelope.Signatures, bundle.DSSEEnvelope.Signatures[0])
		}),
		"a bundle without its leaf certificate": bundleTamperCase(errFulcioLeafCertificateUnreadable, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.VerificationMaterial.Certificate = nil
		}),
		"a leaf certificate that is no DER": bundleTamperCase(errFulcioLeafCertificateUnreadable, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.VerificationMaterial.Certificate.RawBytes = []byte{0x00}
		}),
	}
}

func committedTransparencyLogEntryTamperCases() map[string]attestationBundleTamperCase {
	return map[string]attestationBundleTamperCase{
		"a wrong inclusion proof hash": bundleTamperCase(errRekorInclusionProofMismatch, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.VerificationMaterial.TlogEntries[0].InclusionProof.Hashes[3][0] ^= 0x01
		}),
		"a bad checkpoint signature": bundleTamperCase(errRekorCheckpointSignatureInvalid, func(t *testing.T, bundle *sigstoreAttestationBundle) {
			t.Helper()
			checkpoint := &bundle.VerificationMaterial.TlogEntries[0].InclusionProof.Checkpoint
			checkpoint.Envelope = checkpointWithFlippedSignatureByte(t, checkpoint.Envelope)
		}),
		"an integrated time outside the signed entry timestamp": bundleTamperCase(errRekorSignedEntryTimestampInvalid, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.VerificationMaterial.TlogEntries[0].IntegratedTime++
		}),
		"a transparency log entry without its signed entry timestamp": bundleTamperCase(errRekorSignedEntryTimestampInvalid, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.VerificationMaterial.TlogEntries[0].InclusionPromise = nil
		}),
		"a transparency log entry without its inclusion proof": bundleTamperCase(errRekorInclusionProofMismatch, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.VerificationMaterial.TlogEntries[0].InclusionProof = nil
		}),
		"no transparency log entry": bundleTamperCase(errRekorTransparencyLogEntryMissing, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.VerificationMaterial.TlogEntries = nil
		}),
		"a transparency log entry of another kind": bundleTamperCase(errRekorEntryKindUnexpected, func(_ *testing.T, bundle *sigstoreAttestationBundle) {
			bundle.VerificationMaterial.TlogEntries[0].KindVersion.Kind = "hashedrekord"
		}),
	}
}

func committedTrustedRootAndIdentityTamperCases() map[string]attestationBundleTamperCase {
	return map[string]attestationBundleTamperCase{
		"a leaf from an untrusted certificate authority": trustedRootTamperCase(errFulcioLeafCertificateUntrusted, func(t *testing.T, trustedRoot *sigstoreTrustedRoot) {
			t.Helper()
			authority := newTestCertificateAuthority(t)
			trustedRoot.fulcioCertificateAuthorities = []fulcioCertificateAuthority{{root: authority.certificate, validity: validityPeriod{start: authority.certificate.NotBefore}}}
		}),
		"a trusted root without its CT logs": trustedRootTamperCase(errSignedCertificateTimestampUntrusted, func(_ *testing.T, trustedRoot *sigstoreTrustedRoot) {
			trustedRoot.certificateTransparencyLogKeys = map[[sha256.Size]byte]transparencyLogPublicKey{}
		}),
		"a trusted root without its Rekor log": trustedRootTamperCase(errRekorLogKeyUntrusted, func(_ *testing.T, trustedRoot *sigstoreTrustedRoot) {
			trustedRoot.rekorLogKeys = map[[sha256.Size]byte]transparencyLogPublicKey{}
		}),
		"a Rekor log key expired before the integrated time": trustedRootTamperCase(errRekorLogKeyUntrusted, func(_ *testing.T, trustedRoot *sigstoreTrustedRoot) {
			for keyID, key := range trustedRoot.rekorLogKeys {
				key.validity.end = key.validity.start
				trustedRoot.rekorLogKeys[keyID] = key
			}
		}),
		"another tag in the workflow identity": identityTamperCase("kjanat", "udm-iptv", "v5.0.0-preview.12", recordedGitHubReleaseTagCommit),
		"another source repository digest":     identityTamperCase("kjanat", "udm-iptv", committedAttestationReleaseTag, previousGitHubReleaseTagCommit),
		"another repository":                   identityTamperCase("sigstore", "sigstore", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit),
		"another owner of the repository":      identityTamperCase("attacker", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit),
	}
}

func committedAttestationTamperCases() map[string]attestationBundleTamperCase {
	cases := committedEnvelopeAndCertificateTamperCases()
	maps.Copy(cases, committedTransparencyLogEntryTamperCases())
	maps.Copy(cases, committedTrustedRootAndIdentityTamperCases())

	return cases
}

func TestGitHubReleaseAttestationVerifierRejectsEachTamperedCheck(t *testing.T) {
	t.Parallel()
	for name, tamper := range committedAttestationTamperCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bundle := parseCommittedAttestationBundleForVerification(t)
			if tamper.tamperBundle != nil {
				tamper.tamperBundle(t, bundle)
			}
			trustedRoot := parseEmbeddedTrustedRootForVerification(t)
			if tamper.tamperTrustedRoot != nil {
				tamper.tamperTrustedRoot(t, &trustedRoot)
			}
			candidate := tamper.candidate
			if candidate.release == nil {
				candidate = committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit)
			}
			digest := committedAttestedArtifactDigest(t)
			if tamper.digest != nil {
				digest = tamper.digest(t)
			}
			err := verifyGitHubReleaseAttestationBundle(bundle, trustedRoot, expectationForTheCommittedAttestation(t, candidate, digest))
			if !errors.Is(err, tamper.want) {
				t.Fatalf("verification error = %v, want %v", err, tamper.want)
			}
		})
	}
}

func TestExpectedGitHubReleaseAttestationNeedsTheReleaseTagCommit(t *testing.T) {
	t.Parallel()
	candidate := committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, "")
	_, err := expectedGitHubReleaseAttestation(candidate, committedAttestedArtifactDigest(t))
	if !errors.Is(err, errReleaseTagCommitUnresolved) || !strings.Contains(err.Error(), committedAttestationReleaseTag) {
		t.Fatalf("expectation without the release tag commit: %v", err)
	}
	candidate.releaseTagCommitLookupFailure = errReleaseTagLookupFailed
	_, err = expectedGitHubReleaseAttestation(candidate, committedAttestedArtifactDigest(t))
	if !errors.Is(err, errReleaseTagCommitUnresolved) || !errors.Is(err, errReleaseTagLookupFailed) {
		t.Fatalf("expectation without the release tag commit: %v", err)
	}
	if _, err := expectedGitHubReleaseAttestation(committedAttestationCandidate("kjanat", "udm-iptv", committedAttestationReleaseTag, recordedGitHubReleaseTagCommit), "zz"); err == nil {
		t.Fatal("a digest that is no hex must fail")
	}
}

func acceptedFulcioSignerIdentityCertificates(t *testing.T) map[string]testFulcioLeafCertificateContent {
	t.Helper()

	return map[string]testFulcioLeafCertificateContent{
		"the release workflow at the tag commit": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
		},
		"an old certificate with the raw issuer extension": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions: []pkix.Extension{
				{Id: fulcioIssuerV1ExtensionOID, Value: []byte(githubActionsOIDCIssuer)},
				{Id: fulcioSourceRepositoryURIExtensionOID, Value: derUTF8String(t, "https://github.com/kjanat/udm-iptv")},
				{Id: fulcioSourceRepositoryDigestExtensionOID, Value: derUTF8String(t, recordedGitHubReleaseTagCommit)},
			},
		},
		"both issuer extensions with one issuer": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions: append(
				fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
				pkix.Extension{Id: fulcioIssuerV1ExtensionOID, Value: []byte(githubActionsOIDCIssuer)},
			),
		},
	}
}

func fulcioSignerIdentityCertificatesWithAnotherIssuerOrSource(t *testing.T) map[string]testFulcioLeafCertificateContent {
	t.Helper()

	return map[string]testFulcioLeafCertificateContent{
		"another OIDC issuer": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions:              fulcioGitHubWorkflowExtensions(t, "https://accounts.google.com", "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
		},
		"another OIDC issuer in the raw issuer extension": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions: []pkix.Extension{
				{Id: fulcioIssuerV1ExtensionOID, Value: []byte("https://accounts.google.com")},
				{Id: fulcioSourceRepositoryURIExtensionOID, Value: derUTF8String(t, "https://github.com/kjanat/udm-iptv")},
				{Id: fulcioSourceRepositoryDigestExtensionOID, Value: derUTF8String(t, recordedGitHubReleaseTagCommit)},
			},
		},
		"two issuer extensions that disagree": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions: append(
				fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
				pkix.Extension{Id: fulcioIssuerV1ExtensionOID, Value: []byte("https://accounts.google.com")},
			),
		},
		"no issuer extension": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions: []pkix.Extension{
				{Id: fulcioSourceRepositoryURIExtensionOID, Value: derUTF8String(t, "https://github.com/kjanat/udm-iptv")},
				{Id: fulcioSourceRepositoryDigestExtensionOID, Value: derUTF8String(t, recordedGitHubReleaseTagCommit)},
			},
		},
		"an issuer extension that is no DER string": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions: []pkix.Extension{
				{Id: fulcioIssuerV2ExtensionOID, Value: []byte(githubActionsOIDCIssuer)},
				{Id: fulcioSourceRepositoryURIExtensionOID, Value: derUTF8String(t, "https://github.com/kjanat/udm-iptv")},
				{Id: fulcioSourceRepositoryDigestExtensionOID, Value: derUTF8String(t, recordedGitHubReleaseTagCommit)},
			},
		},
		"a source repository extension that is no DER string": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions: []pkix.Extension{
				{Id: fulcioIssuerV2ExtensionOID, Value: derUTF8String(t, githubActionsOIDCIssuer)},
				{Id: fulcioSourceRepositoryURIExtensionOID, Value: []byte("https://github.com/kjanat/udm-iptv")},
				{Id: fulcioSourceRepositoryDigestExtensionOID, Value: derUTF8String(t, recordedGitHubReleaseTagCommit)},
			},
		},
		"another source repository": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/attacker/udm-iptv", recordedGitHubReleaseTagCommit),
		},
		"another commit than the tag's": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", previousGitHubReleaseTagCommit),
		},
	}
}

func fulcioSignerIdentityCertificatesWithAnotherSubjectAlternativeName(t *testing.T) map[string]testFulcioLeafCertificateContent {
	t.Helper()

	return map[string]testFulcioLeafCertificateContent{
		"another repository's workflow": {
			subjectAlternativeNames: []string{"https://github.com/attacker/udm-iptv/.github/workflows/release.yml@refs/tags/" + committedAttestationReleaseTag},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
		},
		"a branch in place of the tag": {
			subjectAlternativeNames: []string{"https://github.com/kjanat/udm-iptv/.github/workflows/release.yml@refs/heads/master"},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
		},
		"a tag that extends the candidate's": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName + "-rc1"},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
		},
		"another workflow in the repository": {
			subjectAlternativeNames: []string{"https://github.com/kjanat/udm-iptv/.github/workflows/ci.yml@refs/tags/" + committedAttestationReleaseTag},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
		},
		"two URI subject alternative names": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName, "https://github.com/attacker/udm-iptv"},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
		},
		"an email subject alternative name beside the workflow": {
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			emailAddresses:          []string{"attacker@example.com"},
			extensions:              fulcioGitHubWorkflowExtensions(t, githubActionsOIDCIssuer, "https://github.com/kjanat/udm-iptv", recordedGitHubReleaseTagCommit),
		},
	}
}

func TestFulcioSignerIdentityMatchesTheReleaseWorkflowOfTheTag(t *testing.T) {
	t.Parallel()
	authority := newTestCertificateAuthority(t)
	expectation := expectationOfTheCommittedRelease(t)
	for name, content := range acceptedFulcioSignerIdentityCertificates(t) {
		if err := verifyFulcioSignerIdentity(authority.issueTestFulcioLeafCertificate(t, content), expectation); err != nil {
			t.Fatalf("%s must match: %v", name, err)
		}
	}
	rejected := fulcioSignerIdentityCertificatesWithAnotherIssuerOrSource(t)
	maps.Copy(rejected, fulcioSignerIdentityCertificatesWithAnotherSubjectAlternativeName(t))
	for name, content := range rejected {
		err := verifyFulcioSignerIdentity(authority.issueTestFulcioLeafCertificate(t, content), expectation)
		if !errors.Is(err, errFulcioSignerIdentityMismatch) {
			t.Fatalf("identity must reject %s: %v", name, err)
		}
	}
}

func committedLeafCertificateAndIssuer(t *testing.T) (*x509.Certificate, *x509.Certificate) {
	t.Helper()
	bundle := parseCommittedAttestationBundleForVerification(t)
	leaf, err := x509.ParseCertificate(bundle.VerificationMaterial.Certificate.RawBytes)
	if err != nil {
		t.Fatal(err)
	}
	trustedRoot := parseEmbeddedTrustedRootForVerification(t)
	issuer, err := verifyFulcioLeafCertificateChain(leaf, trustedRoot, leaf.NotBefore)
	if err != nil {
		t.Fatal(err)
	}

	return leaf, issuer
}

func assertEachSignedCertificateTimestampTamperFails(t *testing.T, leaf, issuer *x509.Certificate, timestamps []signedCertificateTimestamp, logKeys map[[sha256.Size]byte]transparencyLogPublicKey) {
	t.Helper()
	for name, tamper := range map[string]func(timestamp *signedCertificateTimestamp){
		"a flipped SCT signature byte": func(timestamp *signedCertificateTimestamp) { timestamp.signature[len(timestamp.signature)-1] ^= 0x01 },
		"a shifted SCT timestamp":      func(timestamp *signedCertificateTimestamp) { timestamp.timestamp++ },
		"another SCT hash algorithm":   func(timestamp *signedCertificateTimestamp) { timestamp.hashAlgorithm = 5 },
		"another SCT signature scheme": func(timestamp *signedCertificateTimestamp) { timestamp.signatureAlgorithm = 1 },
		"another SCT version":          func(timestamp *signedCertificateTimestamp) { timestamp.version = 1 },
		"an SCT from an unknown log":   func(timestamp *signedCertificateTimestamp) { timestamp.logID[0] ^= 0x01 },
		"an SCT before its log key":    func(timestamp *signedCertificateTimestamp) { timestamp.timestamp = 0 },
		"an SCT past the int64 range":  func(timestamp *signedCertificateTimestamp) { timestamp.timestamp = math.MaxUint64 },
	} {
		tampered := make([]signedCertificateTimestamp, len(timestamps))
		copy(tampered, timestamps)
		for index := range tampered {
			tampered[index].signature = append([]byte(nil), timestamps[index].signature...)
			tamper(&tampered[index])
		}
		if err := verifySignedCertificateTimestamps(leaf, issuer, tampered, logKeys); !errors.Is(err, errSignedCertificateTimestampUntrusted) {
			t.Fatalf("%s must fail the SCT check: %v", name, err)
		}
	}
}

func TestSignedCertificateTimestampOfTheCommittedLeafVerifiesAndRejectsTampering(t *testing.T) {
	t.Parallel()
	leaf, issuer := committedLeafCertificateAndIssuer(t)
	trustedRoot := parseEmbeddedTrustedRootForVerification(t)
	timestamps, err := parseEmbeddedSignedCertificateTimestamps(leaf)
	if err != nil {
		t.Fatal(err)
	}
	if len(timestamps) == 0 {
		t.Fatal("the committed leaf carries no SCT")
	}
	if err := verifySignedCertificateTimestamps(leaf, issuer, timestamps, trustedRoot.certificateTransparencyLogKeys); err != nil {
		t.Fatalf("the committed SCT must verify: %v", err)
	}
	assertEachSignedCertificateTimestampTamperFails(t, leaf, issuer, timestamps, trustedRoot.certificateTransparencyLogKeys)
	if err := verifySignedCertificateTimestamps(leaf, leaf, timestamps, trustedRoot.certificateTransparencyLogKeys); !errors.Is(err, errSignedCertificateTimestampUntrusted) {
		t.Fatalf("an SCT over another issuer key must fail: %v", err)
	}
	withoutList := newTestCertificateAuthority(t).issueTestFulcioLeafCertificate(t, testFulcioLeafCertificateContent{subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName}})
	if err := verifySignedCertificateTimestamps(withoutList, issuer, timestamps, trustedRoot.certificateTransparencyLogKeys); !errors.Is(err, errSignedCertificateTimestampUntrusted) {
		t.Fatalf("SCTs over a leaf without an SCT list must fail: %v", err)
	}
	if err := verifyEmbeddedSignedCertificateTimestamps(withoutList, issuer, trustedRoot.certificateTransparencyLogKeys); !errors.Is(err, errSignedCertificateTimestampUntrusted) {
		t.Fatalf("a leaf without an SCT list must fail: %v", err)
	}
	if err := verifyEmbeddedSignedCertificateTimestamps(leaf, issuer, trustedRoot.certificateTransparencyLogKeys); err != nil {
		t.Fatalf("the committed leaf must carry a valid SCT: %v", err)
	}
}

func TestSignedCertificateTimestampListParsingRejectsMalformedExtensions(t *testing.T) {
	t.Parallel()
	authority := newTestCertificateAuthority(t)
	withoutList := authority.issueTestFulcioLeafCertificate(t, testFulcioLeafCertificateContent{subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName}})
	if _, err := parseEmbeddedSignedCertificateTimestamps(withoutList); !errors.Is(err, errSignedCertificateTimestampUntrusted) {
		t.Fatalf("a leaf without an SCT list: %v", err)
	}
	if _, err := precertificateTBSWithoutSignedCertificateTimestampList(withoutList.RawTBSCertificate); !errors.Is(err, errSignedCertificateTimestampUntrusted) {
		t.Fatalf("a TBS certificate without an SCT list: %v", err)
	}
	for name, list := range map[string][]byte{
		"an extension value that is no OCTET STRING": {0x01, 0x02},
		"an empty SCT list":                          mustMarshalOctetString(t, []byte{0x00, 0x00}),
		"an SCT list longer than its extension":      mustMarshalOctetString(t, []byte{0x00, 0x09, 0x00}),
		"an SCT longer than the list":                mustMarshalOctetString(t, []byte{0x00, 0x03, 0x00, 0x09, 0x00}),
		"an SCT shorter than its fixed fields":       mustMarshalOctetString(t, []byte{0x00, 0x03, 0x00, 0x01, 0x00}),
	} {
		leaf := authority.issueTestFulcioLeafCertificate(t, testFulcioLeafCertificateContent{
			subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName},
			extensions:              []pkix.Extension{{Id: signedCertificateTimestampListExtensionOID, Value: list}},
		})
		if _, err := parseEmbeddedSignedCertificateTimestamps(leaf); !errors.Is(err, errSignedCertificateTimestampUntrusted) {
			t.Fatalf("%s must fail to parse: %v", name, err)
		}
	}
	for name, tbs := range map[string][]byte{
		"bytes that are no DER":                            {0xff},
		"a TBS certificate with tail":                      append(append([]byte(nil), withoutList.RawTBSCertificate...), 0x00),
		"a TBS element that is no DER":                     {0x30, 0x01, 0xff},
		"extensions that are no DER":                       {0x30, 0x04, 0xa3, 0x02, 0xff, 0xff},
		"an extension that is no DER":                      {0x30, 0x05, 0xa3, 0x03, 0x30, 0x01, 0xff},
		"an extension that starts with no object identity": {0x30, 0x08, 0xa3, 0x06, 0x30, 0x04, 0x30, 0x02, 0x04, 0x00},
	} {
		if _, err := precertificateTBSWithoutSignedCertificateTimestampList(tbs); !errors.Is(err, errSignedCertificateTimestampUntrusted) {
			t.Fatalf("%s must fail: %v", name, err)
		}
	}
}

func mustMarshalOctetString(t *testing.T, content []byte) []byte {
	t.Helper()
	encoded, err := asn1.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}

	return encoded
}

func TestPrecertificateTBSReconstructionDropsOnlyTheSignedCertificateTimestampList(t *testing.T) {
	t.Parallel()
	authority := newTestCertificateAuthority(t)
	onlyList := authority.issueTestFulcioLeafCertificate(t, testFulcioLeafCertificateContent{
		extensions: []pkix.Extension{{Id: signedCertificateTimestampListExtensionOID, Value: mustMarshalOctetString(t, []byte{0x00, 0x00})}},
	})
	reconstructed, err := precertificateTBSWithoutSignedCertificateTimestampList(onlyList.RawTBSCertificate)
	if err != nil {
		t.Fatal(err)
	}
	var tbs struct {
		Raw asn1.RawContent
	}
	if _, err := asn1.Unmarshal(reconstructed, &tbs); err != nil {
		t.Fatalf("the reconstructed TBS certificate must be DER: %v", err)
	}
	if strings.Contains(hex.EncodeToString(reconstructed), hex.EncodeToString(mustMarshalOID(t, signedCertificateTimestampListExtensionOID))) {
		t.Fatal("the reconstructed TBS certificate still carries the SCT list")
	}
	extension := mustMarshalDER(t, pkix.Extension{Id: signedCertificateTimestampListExtensionOID, Value: []byte{0x04, 0x00}})
	extensions := mustMarshalDER(t, asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: extension})
	explicitExtensions := mustMarshalDER(t, asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 3, IsCompound: true, Bytes: extensions})
	onlyExtension := mustMarshalDER(t, asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: append([]byte{0x02, 0x01, 0x01}, explicitExtensions...)})
	withoutExtensions, err := precertificateTBSWithoutSignedCertificateTimestampList(onlyExtension)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(withoutExtensions, []byte{0x30, 0x03, 0x02, 0x01, 0x01}) {
		t.Fatalf("a TBS certificate whose only extension is the SCT list rebuilds as %x", withoutExtensions)
	}
	longContent := bytes.Repeat([]byte{0x05, 0x00}, 200)
	if got := derConstructedValue(derSequenceIdentifier, longContent); !bytes.Equal(got[:4], []byte{0x30, 0x82, 0x01, 0x90}) || len(got) != 4+len(longContent) {
		t.Fatalf("a 400-byte SEQUENCE encodes its length as %x", got[:4])
	}
	leaf, _ := committedLeafCertificateAndIssuer(t)
	committed, err := precertificateTBSWithoutSignedCertificateTimestampList(leaf.RawTBSCertificate)
	if err != nil {
		t.Fatal(err)
	}
	if len(committed) >= len(leaf.RawTBSCertificate) {
		t.Fatalf("reconstructed TBS certificate has %d bytes, the leaf's has %d", len(committed), len(leaf.RawTBSCertificate))
	}
}

func mustMarshalOID(t *testing.T, oid asn1.ObjectIdentifier) []byte {
	t.Helper()

	return mustMarshalDER(t, oid)
}

func mustMarshalDER(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := asn1.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	return encoded
}

func proofCoordinate(t *testing.T, coordinate int64) uint64 {
	t.Helper()
	if coordinate < 0 {
		t.Fatalf("the committed inclusion proof has the negative coordinate %d", coordinate)

		return 0
	}

	return uint64(coordinate)
}

func TestRFC9162InclusionProofVerification(t *testing.T) {
	t.Parallel()
	bundle := parseCommittedAttestationBundleForVerification(t)
	entry := bundle.VerificationMaterial.TlogEntries[0]
	proof := entry.InclusionProof
	leafHash := rfc6962LeafHash(entry.CanonicalizedBody)
	if err := verifyRFC9162InclusionProof(proofCoordinate(t, proof.LogIndex), proofCoordinate(t, proof.TreeSize), leafHash, proof.Hashes, proof.RootHash); err != nil {
		t.Fatalf("the committed inclusion proof must verify: %v", err)
	}
	for name, test := range map[string]struct {
		leafIndex, treeSize uint64
		path                [][]byte
	}{
		"a leaf index past the tree":           {proofCoordinate(t, proof.TreeSize), proofCoordinate(t, proof.TreeSize), proof.Hashes},
		"a path longer than the tree is tall":  {proofCoordinate(t, proof.LogIndex), proofCoordinate(t, proof.TreeSize), append(append([][]byte(nil), proof.Hashes...), proof.Hashes[0])},
		"a path shorter than the tree is tall": {proofCoordinate(t, proof.LogIndex), proofCoordinate(t, proof.TreeSize), proof.Hashes[:len(proof.Hashes)-1]},
		"another leaf index":                   {proofCoordinate(t, proof.LogIndex) + 1, proofCoordinate(t, proof.TreeSize), proof.Hashes},
	} {
		if err := verifyRFC9162InclusionProof(test.leafIndex, test.treeSize, leafHash, test.path, proof.RootHash); !errors.Is(err, errRekorInclusionProofMismatch) {
			t.Fatalf("%s must fail: %v", name, err)
		}
	}
	singleLeaf := rfc6962LeafHash([]byte("only entry"))
	if err := verifyRFC9162InclusionProof(0, 1, singleLeaf, nil, singleLeaf); err != nil {
		t.Fatalf("a one-leaf tree proves its leaf with an empty path: %v", err)
	}
}

func committedRekorLogKey(t *testing.T) transparencyLogPublicKey {
	t.Helper()
	bundle := parseCommittedAttestationBundleForVerification(t)
	trustedRoot := parseEmbeddedTrustedRootForVerification(t)
	keyID := [sha256.Size]byte(bundle.VerificationMaterial.TlogEntries[0].LogID.KeyID)
	key, found := trustedRoot.rekorLogKeys[keyID]
	if !found {
		t.Fatal("the embedded trusted root has no key for the committed Rekor entry")
	}

	return key
}

func TestRekorCheckpointVerification(t *testing.T) {
	t.Parallel()
	bundle := parseCommittedAttestationBundleForVerification(t)
	proof := bundle.VerificationMaterial.TlogEntries[0].InclusionProof
	key := committedRekorLogKey(t)
	if err := verifyRekorCheckpoint(proof.Checkpoint.Envelope, key, proofCoordinate(t, proof.TreeSize), proof.RootHash); err != nil {
		t.Fatalf("the committed checkpoint must verify: %v", err)
	}
	note, signatures, _ := strings.Cut(proof.Checkpoint.Envelope, "\n\n")
	origin, rest, _ := strings.Cut(note, "\n")
	size, rootHash, _ := strings.Cut(rest, "\n")
	otherKeyName, otherKeySignature, _ := strings.Cut(strings.TrimPrefix(signatures, signedNoteSignaturePrefix), " ")
	otherKeyHint, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(otherKeySignature, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	otherKeyHint[0] ^= 0x01
	otherKeyLine := signedNoteSignaturePrefix + otherKeyName + " " + base64.StdEncoding.EncodeToString(otherKeyHint) + "\n"
	for name, envelope := range map[string]string{
		"a note without the blank line":       strings.ReplaceAll(proof.Checkpoint.Envelope, "\n\n", "\n"),
		"a note with two lines":               origin + "\n" + size + "\n\n" + signatures,
		"a tree size that is no number":       origin + "\nsize\n" + rootHash + "\n\n" + signatures,
		"another tree size":                   origin + "\n1\n" + rootHash + "\n\n" + signatures,
		"a root hash that is no base64":       origin + "\n" + size + "\n!!!\n\n" + signatures,
		"another root hash":                   origin + "\n" + size + "\n" + base64.StdEncoding.EncodeToString(make([]byte, sha256.Size)) + "\n\n" + signatures,
		"a signature line without its prefix": note + "\n\n" + strings.TrimPrefix(signatures, signedNoteSignaturePrefix),
		"a signature line without its key":    note + "\n\n" + signedNoteSignaturePrefix + "rekor.sigstore.dev\n",
		"a signature that is no base64":       note + "\n\n" + signedNoteSignaturePrefix + "rekor.sigstore.dev !!!\n",
		"a signature shorter than its hint":   note + "\n\n" + signedNoteSignaturePrefix + "rekor.sigstore.dev AAAA\n",
		"a signature by another key":          note + "\n\n" + otherKeyLine,
		"a flipped signature byte":            checkpointWithFlippedSignatureByte(t, proof.Checkpoint.Envelope),
	} {
		if err := verifyRekorCheckpoint(envelope, key, proofCoordinate(t, proof.TreeSize), proof.RootHash); !errors.Is(err, errRekorCheckpointSignatureInvalid) {
			t.Fatalf("%s must fail: %v", name, err)
		}
	}
	twoSignatures := note + "\n\n" + otherKeyLine + signatures
	if err := verifyRekorCheckpoint(twoSignatures, key, proofCoordinate(t, proof.TreeSize), proof.RootHash); err != nil {
		t.Fatalf("a checkpoint with a witness signature beside Rekor's must verify: %v", err)
	}
}

func rekorEntryBodyWith(t *testing.T, body []byte, edit func(document map[string]any)) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	edit(document)
	rewritten, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}

	return rewritten
}

func jsonObjectIn(value any) map[string]any {
	object, _ := value.(map[string]any)

	return object
}

func jsonArrayIn(value any) []any {
	array, _ := value.([]any)

	return array
}

func rekorEntrySpecSignature(document map[string]any) map[string]any {
	return jsonObjectIn(jsonArrayIn(jsonObjectIn(document["spec"])["signatures"])[0])
}

func TestRekorDSSEEntryBodyMustDescribeTheBundle(t *testing.T) {
	t.Parallel()
	bundle := parseCommittedAttestationBundleForVerification(t)
	leaf, _ := committedLeafCertificateAndIssuer(t)
	content, err := bundle.dsseEnvelopeContent()
	if err != nil {
		t.Fatal(err)
	}
	body := bundle.VerificationMaterial.TlogEntries[0].CanonicalizedBody
	if err := verifyRekorDSSEEntryBodyDescribesTheBundle(body, content, leaf); err != nil {
		t.Fatalf("the committed Rekor entry must describe the committed bundle: %v", err)
	}
	authority := newTestCertificateAuthority(t)
	otherLeaf := authority.issueTestFulcioLeafCertificate(t, testFulcioLeafCertificateContent{subjectAlternativeNames: []string{committedReleaseWorkflowSubjectAlternativeName}})
	otherLeafPEM := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: otherLeaf.Raw}))
	for name, tampered := range map[string][]byte{
		"a body that is no JSON": []byte("{"),
		"another API version":    rekorEntryBodyWith(t, body, func(document map[string]any) { document["apiVersion"] = "0.0.2" }),
		"another entry kind":     rekorEntryBodyWith(t, body, func(document map[string]any) { document["kind"] = "intoto" }),
		"another payload hash": rekorEntryBodyWith(t, body, func(document map[string]any) {
			jsonObjectIn(document["spec"])["payloadHash"] = map[string]any{"algorithm": "sha256", "value": strings.Repeat("0", sha256.Size*2)}
		}),
		"a payload hash in SHA-1": rekorEntryBodyWith(t, body, func(document map[string]any) {
			jsonObjectIn(jsonObjectIn(document["spec"])["payloadHash"])["algorithm"] = "sha1"
		}),
		"another signature": rekorEntryBodyWith(t, body, func(document map[string]any) {
			rekorEntrySpecSignature(document)["signature"] = base64.StdEncoding.EncodeToString([]byte("other"))
		}),
		"another verifier": rekorEntryBodyWith(t, body, func(document map[string]any) { rekorEntrySpecSignature(document)["verifier"] = otherLeafPEM }),
		"a verifier that is no PEM": rekorEntryBodyWith(t, body, func(document map[string]any) {
			rekorEntrySpecSignature(document)["verifier"] = base64.StdEncoding.EncodeToString([]byte("plain"))
		}),
		"two signatures": rekorEntryBodyWith(t, body, func(document map[string]any) {
			spec := jsonObjectIn(document["spec"])
			spec["signatures"] = append(jsonArrayIn(spec["signatures"]), rekorEntrySpecSignature(document))
		}),
	} {
		if err := verifyRekorDSSEEntryBodyDescribesTheBundle(tampered, content, leaf); !errors.Is(err, errRekorEntryBodyDescribesAnotherBundle) {
			t.Fatalf("%s must fail: %v", name, err)
		}
	}
}

func TestRekorEntryUnderAValidSignedEntryTimestampMustDescribeTheBundleAndCarryARekorCheckpoint(t *testing.T) {
	t.Parallel()
	bundle := parseCommittedAttestationBundleForVerification(t)
	leaf, _ := committedLeafCertificateAndIssuer(t)
	content, err := bundle.dsseEnvelopeContent()
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	subjectPublicKeyInfo, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	keyID := sha256.Sum256(subjectPublicKeyInfo)
	testLog := sigstoreTrustedRoot{rekorLogKeys: map[[sha256.Size]byte]transparencyLogPublicKey{
		keyID: {keyID: keyID, publicKey: &privateKey.PublicKey, validity: validityPeriod{start: time.Unix(0, 0)}},
	}}
	signedByTheTestLog := func(body []byte) rekorTransparencyLogEntry {
		entry := bundle.VerificationMaterial.TlogEntries[0]
		entry.LogID.KeyID = keyID[:]
		entry.CanonicalizedBody = body
		digest := sha256.Sum256(rekorSignedEntryTimestampPayload(entry))
		signature, err := ecdsa.SignASN1(rand.Reader, privateKey, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		entry.InclusionPromise = &rekorInclusionPromise{SignedEntryTimestamp: signature}

		return entry
	}
	committedBody := bundle.VerificationMaterial.TlogEntries[0].CanonicalizedBody
	anotherSignature := rekorEntryBodyWith(t, committedBody, func(document map[string]any) {
		rekorEntrySpecSignature(document)["signature"] = base64.StdEncoding.EncodeToString([]byte("other"))
	})
	if _, err := verifyRekorTransparencyLogEntry(signedByTheTestLog(anotherSignature), content, leaf, testLog); !errors.Is(err, errRekorEntryBodyDescribesAnotherBundle) {
		t.Fatalf("a signed entry for another signature must fail: %v", err)
	}
	if _, err := verifyRekorTransparencyLogEntry(signedByTheTestLog(committedBody), content, leaf, testLog); !errors.Is(err, errRekorCheckpointSignatureInvalid) {
		t.Fatalf("a checkpoint signed by another log key must fail: %v", err)
	}
}

func TestInTotoStatementMustNameTheAssetDigest(t *testing.T) {
	t.Parallel()
	digest, err := hex.DecodeString(committedAttestedArtifactDigest(t))
	if err != nil {
		t.Fatal(err)
	}
	statement := func(statementType, subjectDigest string) []byte {
		return []byte(`{"_type":"` + statementType + `","subject":[{"name":"SHA256SUMS","digest":{"sha256":"` + subjectDigest + `"}}]}`)
	}
	upper := strings.ToUpper(hex.EncodeToString(digest))
	if err := verifyInTotoStatementNamesTheAssetDigest(statement(inTotoStatementV1Type, upper), digest); err != nil {
		t.Fatalf("an upper-case hex digest must match: %v", err)
	}
	for name, payload := range map[string][]byte{
		"a payload that is no JSON":       []byte("{"),
		"another statement type":          statement("https://in-toto.io/Statement/v0.1", hex.EncodeToString(digest)),
		"a subject digest that is no hex": statement(inTotoStatementV1Type, "zz"),
		"another subject digest":          statement(inTotoStatementV1Type, flipLastHexDigit(hex.EncodeToString(digest))),
	} {
		if err := verifyInTotoStatementNamesTheAssetDigest(payload, digest); err == nil {
			t.Fatalf("%s must fail", name)
		}
	}
}

func TestDSSEEnvelopeContentDecodesStandardAndURLSafeBase64(t *testing.T) {
	t.Parallel()
	bundle := &sigstoreAttestationBundle{DSSEEnvelope: &dsseEnvelope{
		Payload:     base64.URLEncoding.EncodeToString([]byte{0xfb, 0xff}),
		PayloadType: inTotoPayloadType,
		Signatures:  []dsseSignature{{Sig: base64.StdEncoding.EncodeToString([]byte{0xfb, 0xff})}},
	}}
	content, err := bundle.dsseEnvelopeContent()
	if err != nil {
		t.Fatal(err)
	}
	if string(content.payload) != "\xfb\xff" || string(content.signature) != "\xfb\xff" {
		t.Fatalf("decoded payload %x and signature %x", content.payload, content.signature)
	}
	if got := string(dssePreAuthenticationEncoding("http://example.com/HelloWorld", []byte("hello world"))); got != "DSSEv1 29 http://example.com/HelloWorld 11 hello world" {
		t.Fatalf("PAE = %q", got)
	}
	for name, envelope := range map[string]*dsseEnvelope{
		"no envelope":                   nil,
		"a payload that is no base64":   {Payload: "!!!", PayloadType: inTotoPayloadType, Signatures: []dsseSignature{{Sig: "AA=="}}},
		"a signature that is no base64": {Payload: "AA==", PayloadType: inTotoPayloadType, Signatures: []dsseSignature{{Sig: "!!!"}}},
	} {
		if _, err := (&sigstoreAttestationBundle{DSSEEnvelope: envelope}).dsseEnvelopeContent(); err == nil {
			t.Fatalf("%s must fail", name)
		}
	}
}

func TestParseSigstoreAttestationBundleAcceptsOnlyTheVersion03MediaTypes(t *testing.T) {
	t.Parallel()
	for _, mediaType := range []string{"application/vnd.dev.sigstore.bundle.v0.3+json", "application/vnd.dev.sigstore.bundle+json;version=0.3"} {
		if _, err := parseSigstoreAttestationBundle([]byte(`{"mediaType":"` + mediaType + `"}`)); err != nil {
			t.Fatalf("%s must parse: %v", mediaType, err)
		}
	}
	for name, document := range map[string]string{
		"a bundle that is no JSON": "{",
		"a version 0.2 bundle":     `{"mediaType":"application/vnd.dev.sigstore.bundle+json;version=0.2"}`,
	} {
		if _, err := parseSigstoreAttestationBundle([]byte(document)); !errors.Is(err, errAttestationBundleUnreadable) {
			t.Fatalf("%s must fail to parse: %v", name, err)
		}
	}
}

func trustedRootDocumentWith(t *testing.T, edit func(document map[string]any)) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(embeddedSigstorePublicGoodTrustedRootDocument, &document); err != nil {
		t.Fatal(err)
	}
	edit(document)
	rewritten, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}

	return rewritten
}

func trustedRootListEntry(document map[string]any, list string, index int) map[string]any {
	return jsonObjectIn(jsonArrayIn(document[list])[index])
}

func TestParseSigstoreTrustedRootRejectsMalformedRoots(t *testing.T) {
	t.Parallel()
	trustedRoot := parseEmbeddedTrustedRootForVerification(t)
	if len(trustedRoot.fulcioCertificateAuthorities) != 2 || len(trustedRoot.rekorLogKeys) != 1 || len(trustedRoot.certificateTransparencyLogKeys) != 2 {
		t.Fatalf("embedded root has %d Fulcio CAs, %d ECDSA Rekor keys and %d CT log keys", len(trustedRoot.fulcioCertificateAuthorities), len(trustedRoot.rekorLogKeys), len(trustedRoot.certificateTransparencyLogKeys))
	}
	for name, document := range map[string][]byte{
		"a root that is no JSON": []byte("{"),
		"another media type": trustedRootDocumentWith(t, func(document map[string]any) {
			document["mediaType"] = "application/vnd.dev.sigstore.trustedroot+json;version=0.2"
		}),
		"a Rekor key that is no PKIX key": trustedRootDocumentWith(t, func(document map[string]any) {
			jsonObjectIn(trustedRootListEntry(document, "tlogs", 0)["publicKey"])["rawBytes"] = "AA=="
		}),
		"a CT log key on another curve": trustedRootDocumentWith(t, func(document map[string]any) {
			jsonObjectIn(trustedRootListEntry(document, "ctlogs", 0)["publicKey"])["rawBytes"] = base64.StdEncoding.EncodeToString(mustMarshalP384PublicKey(t))
		}),
		"a CA certificate that is no DER": trustedRootDocumentWith(t, func(document map[string]any) {
			certificates := jsonArrayIn(jsonObjectIn(trustedRootListEntry(document, "certificateAuthorities", 1)["certChain"])["certificates"])
			jsonObjectIn(certificates[0])["rawBytes"] = "AA=="
		}),
		"a CA without certificates": trustedRootDocumentWith(t, func(document map[string]any) {
			jsonObjectIn(trustedRootListEntry(document, "certificateAuthorities", 1)["certChain"])["certificates"] = []any{}
		}),
	} {
		if _, err := parseSigstoreTrustedRoot(document); !errors.Is(err, errSigstoreTrustedRootUnreadable) {
			t.Fatalf("%s must fail to parse: %v", name, err)
		}
	}
}

func mustMarshalP384PublicKey(t *testing.T) []byte {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	return encoded
}

func TestFulcioLeafCertificateChainHonoursTheCertificateAuthorityValidity(t *testing.T) {
	t.Parallel()
	leaf, _ := committedLeafCertificateAndIssuer(t)
	trustedRoot := parseEmbeddedTrustedRootForVerification(t)
	for index := range trustedRoot.fulcioCertificateAuthorities {
		trustedRoot.fulcioCertificateAuthorities[index].validity.end = leaf.NotBefore.Add(-time.Second)
	}
	if _, err := verifyFulcioLeafCertificateChain(leaf, trustedRoot, leaf.NotBefore); !errors.Is(err, errFulcioLeafCertificateUntrusted) {
		t.Fatalf("a Fulcio CA that expired before the signature must fail: %v", err)
	}
	trustedRoot = parseEmbeddedTrustedRootForVerification(t)
	if _, err := verifyFulcioLeafCertificateChain(leaf, trustedRoot, leaf.NotAfter.Add(time.Second)); !errors.Is(err, errFulcioLeafCertificateUntrusted) {
		t.Fatalf("a time after the leaf expired must fail: %v", err)
	}
	authority := newTestCertificateAuthority(t)
	rootAsLeaf := sigstoreTrustedRoot{fulcioCertificateAuthorities: []fulcioCertificateAuthority{{root: authority.certificate, validity: validityPeriod{start: authority.certificate.NotBefore}}}}
	if _, err := verifyFulcioLeafCertificateChain(authority.certificate, rootAsLeaf, authority.certificate.NotBefore); !errors.Is(err, errFulcioLeafCertificateUntrusted) {
		t.Fatalf("a trusted root presented as the leaf must fail: %v", err)
	}
}

func TestDSSESignatureNeedsAnECDSAP256Leaf(t *testing.T) {
	t.Parallel()
	privateKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyDSSESignatureWithLeafKey(&x509.Certificate{PublicKey: &privateKey.PublicKey}, dsseEnvelopeContent{payloadType: inTotoPayloadType}); !errors.Is(err, errDSSEEnvelopeSignatureInvalid) {
		t.Fatalf("a P-384 leaf key must fail: %v", err)
	}
	if err := verifyDSSESignatureWithLeafKey(&x509.Certificate{PublicKey: "not a key"}, dsseEnvelopeContent{payloadType: inTotoPayloadType}); !errors.Is(err, errDSSEEnvelopeSignatureInvalid) {
		t.Fatalf("a leaf without an ECDSA key must fail: %v", err)
	}
}
