package updater

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed sigstore-public-good-trusted-root.json
var embeddedSigstorePublicGoodTrustedRootDocument []byte

const (
	githubActionsOIDCIssuer = "https://token.actions.githubusercontent.com"
	inTotoPayloadType       = "application/vnd.in-toto+json"
	inTotoStatementV1Type   = "https://in-toto.io/Statement/v1"

	sigstoreTrustedRootMediaType        = "application/vnd.dev.sigstore.trustedroot+json;version=0.1"
	sigstoreECDSAP256SHA256KeyDetails   = "PKIX_ECDSA_P256_SHA_256"
	rekorDSSEEntryKind                  = "dsse"
	rekorDSSEEntryVersion               = "0.0.1"
	signedCertificateTimestampVersionV1 = 0
	tlsHashAlgorithmSHA256              = 4
	tlsSignatureAlgorithmECDSA          = 3
	signedNoteKeyHintLength             = 4
	signedNoteSignatureEmDash           = 0x2014
	signedNoteSignaturePrefix           = string(rune(signedNoteSignatureEmDash)) + " "
	checkpointNoteLineCount             = 3
	derSequenceIdentifier               = 0x30
	derExplicitExtensionsIdentifier     = 0xa3
	derLongFormLengthFlag               = 0x80
	derShortFormLengthMask              = 0x7f
	byteMask                            = 0xff

	signedCertificateTimestampMillisecondsLength = 8
)

var (
	sigstoreBundleVersion03MediaTypes = []string{
		"application/vnd.dev.sigstore.bundle.v0.3+json",
		"application/vnd.dev.sigstore.bundle+json;version=0.3",
	}

	fulcioIssuerV1ExtensionOID                 = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 1}
	fulcioIssuerV2ExtensionOID                 = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 8}
	fulcioSourceRepositoryURIExtensionOID      = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 12}
	fulcioSourceRepositoryDigestExtensionOID   = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 13}
	signedCertificateTimestampListExtensionOID = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 4, 2}
)

var (
	errSigstoreTrustedRootUnreadable        = errors.New("sigstore trusted root is unreadable")
	errAttestationBundleUnreadable          = errors.New("attestation bundle is unreadable")
	errDSSEEnvelopeSignatureCount           = errors.New("DSSE envelope must carry exactly one signature")
	errDSSEPayloadTypeUnexpected            = errors.New("DSSE payload type is something other than in-toto")
	errDSSEEnvelopeSignatureInvalid         = errors.New("DSSE signature fails against the leaf certificate key")
	errInTotoStatementSubjectDigestMismatch = errors.New("in-toto statement lists no subject with the asset digest")
	errFulcioLeafCertificateUnreadable      = errors.New("leaf certificate is unreadable")
	errFulcioLeafCertificateUntrusted       = errors.New("leaf certificate chains to no trusted Fulcio certificate authority")
	errSignedCertificateTimestampUntrusted  = errors.New("leaf certificate has no valid SCT from a trusted CT log")
	errRekorTransparencyLogEntryMissing     = errors.New("attestation bundle has no Rekor entry")
	errRekorEntryKindUnexpected             = errors.New("rekor entry kind is something other than dsse 0.0.1")
	errRekorLogKeyUntrusted                 = errors.New("rekor entry comes from a log without a trusted key at its integrated time")
	errRekorSignedEntryTimestampInvalid     = errors.New("rekor signed entry timestamp fails")
	errRekorEntryBodyDescribesAnotherBundle = errors.New("rekor entry body describes another DSSE envelope or leaf certificate")
	errRekorInclusionProofMismatch          = errors.New("rekor inclusion proof fails")
	errRekorCheckpointSignatureInvalid      = errors.New("rekor checkpoint fails")
	errFulcioSignerIdentityMismatch         = errors.New("leaf certificate identity differs from the release workflow at the release tag commit")
)

type githubReleaseAttestationExpectation struct {
	assetDigest                    []byte
	workflowSubjectAlternativeName string
	sourceRepositoryURI            string
	sourceRepositoryDigest         string
}

func expectedGitHubReleaseAttestation(candidate upgradeCandidate, digest string) (githubReleaseAttestationExpectation, error) {
	tag := candidate.release.GetTagName()
	if candidate.releaseTagCommit == "" {
		return githubReleaseAttestationExpectation{}, errors.Join(fmt.Errorf("%w %s", errReleaseTagCommitUnresolved, tag), candidate.releaseTagCommitLookupFailure)
	}
	assetDigest, err := hex.DecodeString(digest)
	if err != nil {
		return githubReleaseAttestationExpectation{}, fmt.Errorf("decode asset digest %s: %w", digest, err)
	}
	repositoryURI := "https://github.com/" + candidate.owner + "/" + candidate.repository

	return githubReleaseAttestationExpectation{
		assetDigest:                    assetDigest,
		workflowSubjectAlternativeName: repositoryURI + "/" + releaseWorkflow + "@refs/tags/" + tag,
		sourceRepositoryURI:            repositoryURI,
		sourceRepositoryDigest:         candidate.releaseTagCommit,
	}, nil
}

type validityPeriod struct {
	start, end time.Time
}

func (period validityPeriod) covers(moment time.Time) bool {
	return !moment.Before(period.start) && (period.end.IsZero() || !moment.After(period.end))
}

type transparencyLogPublicKey struct {
	keyID     [sha256.Size]byte
	publicKey *ecdsa.PublicKey
	validity  validityPeriod
}

type fulcioCertificateAuthority struct {
	root          *x509.Certificate
	intermediates []*x509.Certificate
	validity      validityPeriod
}

type sigstoreTrustedRoot struct {
	fulcioCertificateAuthorities   []fulcioCertificateAuthority
	rekorLogKeys                   map[[sha256.Size]byte]transparencyLogPublicKey
	certificateTransparencyLogKeys map[[sha256.Size]byte]transparencyLogPublicKey
}

type sigstoreTrustedRootValidityPeriodDocument struct {
	Start time.Time  `json:"start"`
	End   *time.Time `json:"end"`
}

func (document sigstoreTrustedRootValidityPeriodDocument) validityPeriod() validityPeriod {
	period := validityPeriod{start: document.Start}
	if document.End != nil {
		period.end = *document.End
	}

	return period
}

type sigstoreTrustedRootTransparencyLogDocument struct {
	PublicKey struct {
		RawBytes   []byte                                    `json:"rawBytes"`
		KeyDetails string                                    `json:"keyDetails"`
		ValidFor   sigstoreTrustedRootValidityPeriodDocument `json:"validFor"`
	} `json:"publicKey"`
}

type sigstoreTrustedRootCertificateAuthorityDocument struct {
	CertChain struct {
		Certificates []struct {
			RawBytes []byte `json:"rawBytes"`
		} `json:"certificates"`
	} `json:"certChain"`
	ValidFor sigstoreTrustedRootValidityPeriodDocument `json:"validFor"`
}

type sigstoreTrustedRootDocument struct {
	MediaType              string                                            `json:"mediaType"`
	Tlogs                  []sigstoreTrustedRootTransparencyLogDocument      `json:"tlogs"`
	CertificateAuthorities []sigstoreTrustedRootCertificateAuthorityDocument `json:"certificateAuthorities"`
	Ctlogs                 []sigstoreTrustedRootTransparencyLogDocument      `json:"ctlogs"`
}

func parseSigstoreTrustedRoot(data []byte) (sigstoreTrustedRoot, error) {
	var document sigstoreTrustedRootDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return sigstoreTrustedRoot{}, fmt.Errorf("%w: %w", errSigstoreTrustedRootUnreadable, err)
	}
	if document.MediaType != sigstoreTrustedRootMediaType {
		return sigstoreTrustedRoot{}, fmt.Errorf("%w: media type %q", errSigstoreTrustedRootUnreadable, document.MediaType)
	}
	rekorLogKeys, err := parseTrustedTransparencyLogKeys(document.Tlogs)
	if err != nil {
		return sigstoreTrustedRoot{}, err
	}
	certificateTransparencyLogKeys, err := parseTrustedTransparencyLogKeys(document.Ctlogs)
	if err != nil {
		return sigstoreTrustedRoot{}, err
	}
	authorities := make([]fulcioCertificateAuthority, 0, len(document.CertificateAuthorities))
	for _, authorityDocument := range document.CertificateAuthorities {
		authority, err := parseFulcioCertificateAuthority(authorityDocument)
		if err != nil {
			return sigstoreTrustedRoot{}, err
		}
		authorities = append(authorities, authority)
	}

	return sigstoreTrustedRoot{
		fulcioCertificateAuthorities:   authorities,
		rekorLogKeys:                   rekorLogKeys,
		certificateTransparencyLogKeys: certificateTransparencyLogKeys,
	}, nil
}

// RFC 6962 section 3.2 and the Rekor log ID both identify a log key by the SHA-256 of its DER SubjectPublicKeyInfo.
func parseTrustedTransparencyLogKeys(documents []sigstoreTrustedRootTransparencyLogDocument) (map[[sha256.Size]byte]transparencyLogPublicKey, error) {
	keys := make(map[[sha256.Size]byte]transparencyLogPublicKey, len(documents))
	for _, document := range documents {
		if document.PublicKey.KeyDetails != sigstoreECDSAP256SHA256KeyDetails {
			continue
		}
		publicKey, err := parseECDSAP256PublicKey(document.PublicKey.RawBytes)
		if err != nil {
			return nil, err
		}
		keyID := sha256.Sum256(document.PublicKey.RawBytes)
		keys[keyID] = transparencyLogPublicKey{keyID: keyID, publicKey: publicKey, validity: document.PublicKey.ValidFor.validityPeriod()}
	}

	return keys, nil
}

func parseECDSAP256PublicKey(subjectPublicKeyInfo []byte) (*ecdsa.PublicKey, error) {
	parsed, err := x509.ParsePKIXPublicKey(subjectPublicKeyInfo)
	if err != nil {
		return nil, fmt.Errorf("%w: log key: %w", errSigstoreTrustedRootUnreadable, err)
	}
	publicKey, isECDSA := parsed.(*ecdsa.PublicKey)
	if !isECDSA || publicKey.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: log key is no ECDSA P-256 key", errSigstoreTrustedRootUnreadable)
	}

	return publicKey, nil
}

func parseFulcioCertificateAuthority(document sigstoreTrustedRootCertificateAuthorityDocument) (fulcioCertificateAuthority, error) {
	chain := make([]*x509.Certificate, 0, len(document.CertChain.Certificates))
	for _, certificate := range document.CertChain.Certificates {
		parsed, err := x509.ParseCertificate(certificate.RawBytes)
		if err != nil {
			return fulcioCertificateAuthority{}, fmt.Errorf("%w: Fulcio certificate: %w", errSigstoreTrustedRootUnreadable, err)
		}
		chain = append(chain, parsed)
	}
	if len(chain) == 0 {
		return fulcioCertificateAuthority{}, fmt.Errorf("%w: Fulcio certificate authority without certificates", errSigstoreTrustedRootUnreadable)
	}

	return fulcioCertificateAuthority{root: chain[len(chain)-1], intermediates: chain[:len(chain)-1], validity: document.ValidFor.validityPeriod()}, nil
}

type sigstoreAttestationBundle struct {
	MediaType            string                                  `json:"mediaType"`
	VerificationMaterial sigstoreAttestationVerificationMaterial `json:"verificationMaterial"`
	DSSEEnvelope         *dsseEnvelope                           `json:"dsseEnvelope,omitempty"`
}

type sigstoreAttestationVerificationMaterial struct {
	Certificate *sigstoreX509Certificate    `json:"certificate,omitempty"`
	TlogEntries []rekorTransparencyLogEntry `json:"tlogEntries"`
}

type sigstoreX509Certificate struct {
	RawBytes []byte `json:"rawBytes"`
}

type rekorTransparencyLogEntry struct {
	LogIndex          int64                  `json:"logIndex,string"`
	LogID             rekorLogIdentifier     `json:"logId"`
	KindVersion       rekorKindVersion       `json:"kindVersion"`
	IntegratedTime    int64                  `json:"integratedTime,string"`
	InclusionPromise  *rekorInclusionPromise `json:"inclusionPromise,omitempty"`
	InclusionProof    *rekorInclusionProof   `json:"inclusionProof,omitempty"`
	CanonicalizedBody []byte                 `json:"canonicalizedBody"`
}

type rekorLogIdentifier struct {
	KeyID []byte `json:"keyId"`
}

type rekorKindVersion struct {
	Kind    string `json:"kind"`
	Version string `json:"version"`
}

type rekorInclusionPromise struct {
	SignedEntryTimestamp []byte `json:"signedEntryTimestamp"`
}

type rekorInclusionProof struct {
	LogIndex   int64           `json:"logIndex,string"`
	RootHash   []byte          `json:"rootHash"`
	TreeSize   int64           `json:"treeSize,string"`
	Hashes     [][]byte        `json:"hashes"`
	Checkpoint rekorCheckpoint `json:"checkpoint"`
}

type rekorCheckpoint struct {
	Envelope string `json:"envelope"`
}

type dsseEnvelope struct {
	Payload     string          `json:"payload"`
	PayloadType string          `json:"payloadType"`
	Signatures  []dsseSignature `json:"signatures"`
}

type dsseSignature struct {
	Sig string `json:"sig"`
}

func parseSigstoreAttestationBundle(data []byte) (*sigstoreAttestationBundle, error) {
	bundle := &sigstoreAttestationBundle{}
	if err := json.Unmarshal(decompressBundle(data), bundle); err != nil {
		return nil, fmt.Errorf("%w: %w", errAttestationBundleUnreadable, err)
	}
	if !slices.Contains(sigstoreBundleVersion03MediaTypes, bundle.MediaType) {
		return nil, fmt.Errorf("%w: media type %q", errAttestationBundleUnreadable, bundle.MediaType)
	}

	return bundle, nil
}

type dsseEnvelopeContent struct {
	payloadType string
	payload     []byte
	signature   []byte
}

// The DSSE protocol accepts standard and URL-safe base64 for the payload and the signature.
func decodeDSSEBase64(encoded string) ([]byte, error) {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err == nil {
		return decoded, nil
	}
	decoded, err = base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode DSSE base64: %w", err)
	}

	return decoded, nil
}

func (bundle *sigstoreAttestationBundle) dsseEnvelopeContent() (dsseEnvelopeContent, error) {
	envelope := bundle.DSSEEnvelope
	if envelope == nil {
		return dsseEnvelopeContent{}, fmt.Errorf("%w: no DSSE envelope", errAttestationBundleUnreadable)
	}
	if len(envelope.Signatures) != 1 {
		return dsseEnvelopeContent{}, fmt.Errorf("%w: %d signatures", errDSSEEnvelopeSignatureCount, len(envelope.Signatures))
	}
	payload, err := decodeDSSEBase64(envelope.Payload)
	if err != nil {
		return dsseEnvelopeContent{}, fmt.Errorf("%w: payload: %w", errAttestationBundleUnreadable, err)
	}
	signature, err := decodeDSSEBase64(envelope.Signatures[0].Sig)
	if err != nil {
		return dsseEnvelopeContent{}, fmt.Errorf("%w: signature: %w", errAttestationBundleUnreadable, err)
	}

	return dsseEnvelopeContent{payloadType: envelope.PayloadType, payload: payload, signature: signature}, nil
}

func verifyGitHubReleaseAttestationBundle(bundle *sigstoreAttestationBundle, trustedRoot sigstoreTrustedRoot, expectation githubReleaseAttestationExpectation) error {
	content, err := bundle.dsseEnvelopeContent()
	if err != nil {
		return err
	}
	if content.payloadType != inTotoPayloadType {
		return fmt.Errorf("%w: %q", errDSSEPayloadTypeUnexpected, content.payloadType)
	}
	if err := verifyInTotoStatementNamesTheAssetDigest(content.payload, expectation.assetDigest); err != nil {
		return err
	}
	if bundle.VerificationMaterial.Certificate == nil {
		return fmt.Errorf("%w: the bundle carries no certificate", errFulcioLeafCertificateUnreadable)
	}
	leaf, err := x509.ParseCertificate(bundle.VerificationMaterial.Certificate.RawBytes)
	if err != nil {
		return fmt.Errorf("%w: %w", errFulcioLeafCertificateUnreadable, err)
	}
	if err := verifyDSSESignatureWithLeafKey(leaf, content); err != nil {
		return err
	}
	integratedTime, err := verifyRekorTransparencyLogEntries(bundle.VerificationMaterial.TlogEntries, content, leaf, trustedRoot)
	if err != nil {
		return err
	}
	issuer, err := verifyFulcioLeafCertificateChain(leaf, trustedRoot, integratedTime)
	if err != nil {
		return err
	}
	if err := verifyEmbeddedSignedCertificateTimestamps(leaf, issuer, trustedRoot.certificateTransparencyLogKeys); err != nil {
		return err
	}

	return verifyFulcioSignerIdentity(leaf, expectation)
}

type inTotoStatement struct {
	StatementType string `json:"_type"`
	Subject       []struct {
		Digest map[string]string `json:"digest"`
	} `json:"subject"`
}

func verifyInTotoStatementNamesTheAssetDigest(payload, assetDigest []byte) error {
	var statement inTotoStatement
	if err := json.Unmarshal(payload, &statement); err != nil {
		return fmt.Errorf("%w: in-toto statement: %w", errAttestationBundleUnreadable, err)
	}
	if statement.StatementType != inTotoStatementV1Type {
		return fmt.Errorf("%w: in-toto statement type %q", errAttestationBundleUnreadable, statement.StatementType)
	}
	for _, subject := range statement.Subject {
		subjectDigest, err := hex.DecodeString(subject.Digest["sha256"])
		if err == nil && bytes.Equal(subjectDigest, assetDigest) {
			return nil
		}
	}

	return fmt.Errorf("%w: sha256:%x", errInTotoStatementSubjectDigestMismatch, assetDigest)
}

// The DSSE protocol signs PAE(type, body) = "DSSEv1" SP LEN(type) SP type SP LEN(body) SP body.
func dssePreAuthenticationEncoding(payloadType string, payload []byte) []byte {
	encoded := fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(payloadType), payloadType, len(payload))

	return append(encoded, payload...)
}

func verifyDSSESignatureWithLeafKey(leaf *x509.Certificate, content dsseEnvelopeContent) error {
	publicKey, isECDSA := leaf.PublicKey.(*ecdsa.PublicKey)
	if !isECDSA || publicKey.Curve != elliptic.P256() {
		return fmt.Errorf("%w: the leaf key is no ECDSA P-256 key", errDSSEEnvelopeSignatureInvalid)
	}
	digest := sha256.Sum256(dssePreAuthenticationEncoding(content.payloadType, content.payload))
	if !ecdsa.VerifyASN1(publicKey, digest[:], content.signature) {
		return errDSSEEnvelopeSignatureInvalid
	}

	return nil
}

func verifyRekorTransparencyLogEntries(entries []rekorTransparencyLogEntry, content dsseEnvelopeContent, leaf *x509.Certificate, trustedRoot sigstoreTrustedRoot) (time.Time, error) {
	if len(entries) == 0 {
		return time.Time{}, errRekorTransparencyLogEntryMissing
	}
	rejections := make([]error, 0, len(entries))
	for _, entry := range entries {
		integratedTime, err := verifyRekorTransparencyLogEntry(entry, content, leaf, trustedRoot)
		if err == nil {
			return integratedTime, nil
		}
		rejections = append(rejections, err)
	}

	return time.Time{}, errors.Join(rejections...)
}

func verifyRekorTransparencyLogEntry(entry rekorTransparencyLogEntry, content dsseEnvelopeContent, leaf *x509.Certificate, trustedRoot sigstoreTrustedRoot) (time.Time, error) {
	if entry.KindVersion.Kind != rekorDSSEEntryKind || entry.KindVersion.Version != rekorDSSEEntryVersion {
		return time.Time{}, fmt.Errorf("%w: %s %s", errRekorEntryKindUnexpected, entry.KindVersion.Kind, entry.KindVersion.Version)
	}
	integratedTime := time.Unix(entry.IntegratedTime, 0)
	logKey, err := trustedRekorLogKeyAtIntegratedTime(entry, trustedRoot, integratedTime)
	if err != nil {
		return time.Time{}, err
	}
	if err := verifyRekorSignedEntryTimestamp(entry, logKey); err != nil {
		return time.Time{}, err
	}
	if err := verifyRekorDSSEEntryBodyDescribesTheBundle(entry.CanonicalizedBody, content, leaf); err != nil {
		return time.Time{}, err
	}
	if err := verifyRekorInclusionProofUnderTheSignedCheckpoint(entry, logKey); err != nil {
		return time.Time{}, err
	}

	return integratedTime, nil
}

func trustedRekorLogKeyAtIntegratedTime(entry rekorTransparencyLogEntry, trustedRoot sigstoreTrustedRoot, integratedTime time.Time) (transparencyLogPublicKey, error) {
	keyID := [sha256.Size]byte{}
	copy(keyID[:], entry.LogID.KeyID)
	logKey, trusted := trustedRoot.rekorLogKeys[keyID]
	if len(entry.LogID.KeyID) != sha256.Size || !trusted || !logKey.validity.covers(integratedTime) {
		return transparencyLogPublicKey{}, fmt.Errorf("%w: log %x at %s", errRekorLogKeyUntrusted, entry.LogID.KeyID, integratedTime.UTC().Format(time.RFC3339))
	}

	return logKey, nil
}

func verifyRekorInclusionProofUnderTheSignedCheckpoint(entry rekorTransparencyLogEntry, logKey transparencyLogPublicKey) error {
	proof := entry.InclusionProof
	if proof == nil || proof.LogIndex < 0 || proof.TreeSize < 0 {
		return fmt.Errorf("%w: the entry carries no usable inclusion proof", errRekorInclusionProofMismatch)
	}
	if err := verifyRFC9162InclusionProof(uint64(proof.LogIndex), uint64(proof.TreeSize), rfc6962LeafHash(entry.CanonicalizedBody), proof.Hashes, proof.RootHash); err != nil {
		return err
	}

	return verifyRekorCheckpoint(proof.Checkpoint.Envelope, logKey, uint64(proof.TreeSize), proof.RootHash)
}

// Rekor signs the RFC 8785 JSON serialization of body, integratedTime, logID and logIndex, and base64, hex and decimal digits need no JSON escapes.
func rekorSignedEntryTimestampPayload(entry rekorTransparencyLogEntry) []byte {
	return fmt.Appendf(nil, `{"body":"%s","integratedTime":%d,"logID":"%s","logIndex":%d}`,
		base64.StdEncoding.EncodeToString(entry.CanonicalizedBody), entry.IntegratedTime, hex.EncodeToString(entry.LogID.KeyID), entry.LogIndex)
}

func verifyRekorSignedEntryTimestamp(entry rekorTransparencyLogEntry, logKey transparencyLogPublicKey) error {
	if entry.InclusionPromise == nil {
		return fmt.Errorf("%w: the entry carries no inclusion promise", errRekorSignedEntryTimestampInvalid)
	}
	digest := sha256.Sum256(rekorSignedEntryTimestampPayload(entry))
	if !ecdsa.VerifyASN1(logKey.publicKey, digest[:], entry.InclusionPromise.SignedEntryTimestamp) {
		return errRekorSignedEntryTimestampInvalid
	}

	return nil
}

type rekorDSSEEntrySignature struct {
	Signature []byte `json:"signature"`
	Verifier  []byte `json:"verifier"`
}

type rekorDSSEEntryBody struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		PayloadHash struct {
			Algorithm string `json:"algorithm"`
			Value     string `json:"value"`
		} `json:"payloadHash"`
		Signatures []rekorDSSEEntrySignature `json:"signatures"`
	} `json:"spec"`
}

func verifyRekorDSSEEntryBodyDescribesTheBundle(canonicalizedBody []byte, content dsseEnvelopeContent, leaf *x509.Certificate) error {
	var body rekorDSSEEntryBody
	if err := json.Unmarshal(canonicalizedBody, &body); err != nil {
		return fmt.Errorf("%w: %w", errRekorEntryBodyDescribesAnotherBundle, err)
	}
	if body.APIVersion != rekorDSSEEntryVersion || body.Kind != rekorDSSEEntryKind {
		return fmt.Errorf("%w: body of kind %s %s", errRekorEntryBodyDescribesAnotherBundle, body.Kind, body.APIVersion)
	}
	payloadHash := sha256.Sum256(content.payload)
	if body.Spec.PayloadHash.Algorithm != "sha256" || body.Spec.PayloadHash.Value != hex.EncodeToString(payloadHash[:]) {
		return fmt.Errorf("%w: payload hash %s:%s", errRekorEntryBodyDescribesAnotherBundle, body.Spec.PayloadHash.Algorithm, body.Spec.PayloadHash.Value)
	}

	return verifyRekorDSSEEntrySignaturesDescribeTheBundle(body.Spec.Signatures, content, leaf)
}

func verifyRekorDSSEEntrySignaturesDescribeTheBundle(signatures []rekorDSSEEntrySignature, content dsseEnvelopeContent, leaf *x509.Certificate) error {
	if len(signatures) != 1 {
		return fmt.Errorf("%w: %d signatures", errRekorEntryBodyDescribesAnotherBundle, len(signatures))
	}
	signature := signatures[0]
	if !bytes.Equal(signature.Signature, content.signature) {
		return fmt.Errorf("%w: another signature", errRekorEntryBodyDescribesAnotherBundle)
	}
	verifier, _ := pem.Decode(signature.Verifier)
	if verifier == nil || verifier.Type != "CERTIFICATE" || !bytes.Equal(verifier.Bytes, leaf.Raw) {
		return fmt.Errorf("%w: another verifier certificate", errRekorEntryBodyDescribesAnotherBundle)
	}

	return nil
}

// RFC 6962 section 2.1 defines the leaf hash as SHA-256(0x00 || entry) and the node hash as SHA-256(0x01 || left || right).
func rfc6962LeafHash(entry []byte) []byte {
	hash := sha256.New()
	hash.Write([]byte{0x00})
	hash.Write(entry)

	return hash.Sum(nil)
}

func rfc6962NodeHash(left, right []byte) []byte {
	hash := sha256.New()
	hash.Write([]byte{0x01})
	hash.Write(left)
	hash.Write(right)

	return hash.Sum(nil)
}

// This loop follows the inclusion proof algorithm of RFC 9162 section 2.1.3.2.
func verifyRFC9162InclusionProof(leafIndex, treeSize uint64, leafHash []byte, path [][]byte, rootHash []byte) error {
	if leafIndex >= treeSize {
		return fmt.Errorf("%w: leaf %d of a tree of %d", errRekorInclusionProofMismatch, leafIndex, treeSize)
	}
	fn, sn := leafIndex, treeSize-1
	r := leafHash
	for _, p := range path {
		if sn == 0 {
			return fmt.Errorf("%w: the path is longer than the tree is tall", errRekorInclusionProofMismatch)
		}
		if fn&1 == 1 || fn == sn {
			r = rfc6962NodeHash(p, r)
			for fn&1 == 0 && fn != 0 {
				fn >>= 1
				sn >>= 1
			}
		} else {
			r = rfc6962NodeHash(r, p)
		}
		fn >>= 1
		sn >>= 1
	}
	if sn != 0 || !bytes.Equal(r, rootHash) {
		return fmt.Errorf("%w: the path leads to another root hash", errRekorInclusionProofMismatch)
	}

	return nil
}

// In a C2SP signed note the text ends at the newline before the blank line, and each signature line holds an em dash, the key name and base64 of a 4-byte key hint and the signature.
func verifyRekorCheckpoint(envelope string, logKey transparencyLogPublicKey, treeSize uint64, rootHash []byte) error {
	note, signatureLines, found := strings.Cut(envelope, "\n\n")
	if !found {
		return fmt.Errorf("%w: the checkpoint has no blank line", errRekorCheckpointSignatureInvalid)
	}
	note += "\n"
	if err := verifyCheckpointNoteNamesTheProofTree(note, treeSize, rootHash); err != nil {
		return err
	}
	noteDigest := sha256.Sum256([]byte(note))
	for line := range strings.SplitSeq(strings.TrimSuffix(signatureLines, "\n"), "\n") {
		signature, err := parseSignedNoteSignatureLine(line)
		if err != nil {
			return err
		}
		if bytes.Equal(signature[:signedNoteKeyHintLength], logKey.keyID[:signedNoteKeyHintLength]) && ecdsa.VerifyASN1(logKey.publicKey, noteDigest[:], signature[signedNoteKeyHintLength:]) {
			return nil
		}
	}

	return fmt.Errorf("%w: no signature line verifies with the Rekor key", errRekorCheckpointSignatureInvalid)
}

// A C2SP tlog-checkpoint note starts with the origin line, the decimal tree size line and the base64 root hash line.
func verifyCheckpointNoteNamesTheProofTree(note string, treeSize uint64, rootHash []byte) error {
	lines := strings.SplitN(note, "\n", checkpointNoteLineCount+1)
	if len(lines) <= checkpointNoteLineCount {
		return fmt.Errorf("%w: the checkpoint has %d lines", errRekorCheckpointSignatureInvalid, len(lines)-1)
	}
	size, err := strconv.ParseUint(lines[1], 10, 64)
	if err != nil || size != treeSize {
		return fmt.Errorf("%w: checkpoint tree size %q for a proof of %d", errRekorCheckpointSignatureInvalid, lines[1], treeSize)
	}
	checkpointRootHash, err := base64.StdEncoding.DecodeString(lines[2])
	if err != nil || !bytes.Equal(checkpointRootHash, rootHash) {
		return fmt.Errorf("%w: checkpoint root hash %q", errRekorCheckpointSignatureInvalid, lines[2])
	}

	return nil
}

func parseSignedNoteSignatureLine(line string) ([]byte, error) {
	nameAndSignature, found := strings.CutPrefix(line, signedNoteSignaturePrefix)
	if !found {
		return nil, fmt.Errorf("%w: signature line %q", errRekorCheckpointSignatureInvalid, line)
	}
	_, encoded, found := strings.Cut(nameAndSignature, " ")
	if !found {
		return nil, fmt.Errorf("%w: signature line %q has no key name", errRekorCheckpointSignatureInvalid, line)
	}
	signature, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(signature) <= signedNoteKeyHintLength {
		return nil, fmt.Errorf("%w: signature line %q", errRekorCheckpointSignatureInvalid, line)
	}

	return signature, nil
}

func verifyFulcioLeafCertificateChain(leaf *x509.Certificate, trustedRoot sigstoreTrustedRoot, signingTime time.Time) (*x509.Certificate, error) {
	rejections := []error{errFulcioLeafCertificateUntrusted}
	for _, authority := range trustedRoot.fulcioCertificateAuthorities {
		if !authority.validity.covers(signingTime) {
			continue
		}
		roots := x509.NewCertPool()
		roots.AddCert(authority.root)
		intermediates := x509.NewCertPool()
		for _, intermediate := range authority.intermediates {
			intermediates.AddCert(intermediate)
		}
		chains, err := leaf.Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			CurrentTime:   signingTime,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		})
		if err != nil {
			rejections = append(rejections, err)

			continue
		}
		if len(chains[0]) < 2 {
			return nil, fmt.Errorf("%w: the leaf is a trusted root", errFulcioLeafCertificateUntrusted)
		}

		return chains[0][1], nil
	}

	return nil, errors.Join(rejections...)
}

type signedCertificateTimestamp struct {
	version            uint8
	logID              [sha256.Size]byte
	timestamp          uint64
	extensions         []byte
	hashAlgorithm      uint8
	signatureAlgorithm uint8
	signature          []byte
}

type tlsReader struct {
	data []byte
	ok   bool
}

func (reader *tlsReader) take(length int) []byte {
	if !reader.ok || len(reader.data) < length {
		reader.ok = false

		return nil
	}
	taken := reader.data[:length]
	reader.data = reader.data[length:]

	return taken
}

func (reader *tlsReader) uint8() uint8 {
	if taken := reader.take(1); taken != nil {
		return taken[0]
	}

	return 0
}

func (reader *tlsReader) uint16LengthPrefixed() []byte {
	length := reader.take(2)
	if length == nil {
		return nil
	}

	return reader.take(int(binary.BigEndian.Uint16(length)))
}

// In RFC 6962 section 3.3 the extension holds a DER OCTET STRING around a TLS SignedCertificateTimestampList of 2-byte length-prefixed SCTs.
func parseEmbeddedSignedCertificateTimestamps(leaf *x509.Certificate) ([]signedCertificateTimestamp, error) {
	for _, extension := range leaf.Extensions {
		if !extension.Id.Equal(signedCertificateTimestampListExtensionOID) {
			continue
		}
		var list []byte
		rest, err := asn1.Unmarshal(extension.Value, &list)
		if err != nil || len(rest) != 0 {
			return nil, fmt.Errorf("%w: the SCT list extension is no OCTET STRING", errSignedCertificateTimestampUntrusted)
		}
		outer := tlsReader{data: list, ok: true}
		entryList := outer.uint16LengthPrefixed()
		if !outer.ok || len(outer.data) != 0 || len(entryList) == 0 {
			return nil, fmt.Errorf("%w: malformed SCT list", errSignedCertificateTimestampUntrusted)
		}
		entries := tlsReader{data: entryList, ok: true}
		var timestamps []signedCertificateTimestamp
		for len(entries.data) > 0 {
			serialized := entries.uint16LengthPrefixed()
			timestamp, err := parseSignedCertificateTimestamp(serialized, entries.ok)
			if err != nil {
				return nil, err
			}
			timestamps = append(timestamps, timestamp)
		}

		return timestamps, nil
	}

	return nil, fmt.Errorf("%w: the leaf carries no SCT list", errSignedCertificateTimestampUntrusted)
}

// An RFC 6962 section 3.2 SCT holds a version, a 32-byte log ID, a millisecond timestamp, extensions and an RFC 5246 digitally-signed element.
func parseSignedCertificateTimestamp(serialized []byte, serializedOK bool) (signedCertificateTimestamp, error) {
	reader := tlsReader{data: serialized, ok: serializedOK}
	timestamp := signedCertificateTimestamp{version: reader.uint8()}
	copy(timestamp.logID[:], reader.take(sha256.Size))
	if timestampBytes := reader.take(signedCertificateTimestampMillisecondsLength); timestampBytes != nil {
		timestamp.timestamp = binary.BigEndian.Uint64(timestampBytes)
	}
	timestamp.extensions = reader.uint16LengthPrefixed()
	timestamp.hashAlgorithm = reader.uint8()
	timestamp.signatureAlgorithm = reader.uint8()
	timestamp.signature = reader.uint16LengthPrefixed()
	if !reader.ok || len(reader.data) != 0 {
		return signedCertificateTimestamp{}, fmt.Errorf("%w: malformed SCT", errSignedCertificateTimestampUntrusted)
	}

	return timestamp, nil
}

func verifyEmbeddedSignedCertificateTimestamps(leaf, issuer *x509.Certificate, logKeys map[[sha256.Size]byte]transparencyLogPublicKey) error {
	timestamps, err := parseEmbeddedSignedCertificateTimestamps(leaf)
	if err != nil {
		return err
	}

	return verifySignedCertificateTimestamps(leaf, issuer, timestamps, logKeys)
}

func verifySignedCertificateTimestamps(leaf, issuer *x509.Certificate, timestamps []signedCertificateTimestamp, logKeys map[[sha256.Size]byte]transparencyLogPublicKey) error {
	tbs, err := precertificateTBSWithoutSignedCertificateTimestampList(leaf.RawTBSCertificate)
	if err != nil {
		return err
	}
	issuerKeyHash := sha256.Sum256(issuer.RawSubjectPublicKeyInfo)
	for _, timestamp := range timestamps {
		logKey, trusted := logKeys[timestamp.logID]
		if !trusted || timestamp.timestamp > math.MaxInt64 || !logKey.validity.covers(time.UnixMilli(int64(timestamp.timestamp))) {
			continue
		}
		if timestamp.version != signedCertificateTimestampVersionV1 || timestamp.hashAlgorithm != tlsHashAlgorithmSHA256 || timestamp.signatureAlgorithm != tlsSignatureAlgorithmECDSA {
			continue
		}
		digest := sha256.Sum256(precertificateSignedCertificateTimestampInput(timestamp, issuerKeyHash, tbs))
		if ecdsa.VerifyASN1(logKey.publicKey, digest[:], timestamp.signature) {
			return nil
		}
	}

	return errSignedCertificateTimestampUntrusted
}

// For a precert_entry the RFC 6962 section 3.2 SCT signs version, signature_type 0, timestamp, entry_type 1, issuer_key_hash, the TBSCertificate and the extensions.
func precertificateSignedCertificateTimestampInput(timestamp signedCertificateTimestamp, issuerKeyHash [sha256.Size]byte, tbs []byte) []byte {
	input := []byte{timestamp.version, 0}
	input = binary.BigEndian.AppendUint64(input, timestamp.timestamp)
	input = binary.BigEndian.AppendUint16(input, 1)
	input = append(input, issuerKeyHash[:]...)
	input = append(input, byte(len(tbs)>>16&byteMask), byte(len(tbs)>>8&byteMask), byte(len(tbs)&byteMask))
	input = append(input, tbs...)
	input = binary.BigEndian.AppendUint16(input, uint16(len(timestamp.extensions)&math.MaxUint16))

	return append(input, timestamp.extensions...)
}

func derConstructedValue(identifier byte, content []byte) []byte {
	encoded := []byte{identifier}
	if len(content) < derLongFormLengthFlag {
		encoded = append(encoded, byte(len(content)&derShortFormLengthMask))
	} else {
		var lengthBytes []byte
		for remaining := len(content); remaining > 0; remaining >>= 8 {
			lengthBytes = append([]byte{byte(remaining & byteMask)}, lengthBytes...)
		}
		encoded = append(encoded, derLongFormLengthFlag|byte(len(lengthBytes)&derShortFormLengthMask))
		encoded = append(encoded, lengthBytes...)
	}

	return append(encoded, content...)
}

// RFC 6962 section 3.2 lets a verifier rebuild the precertificate TBSCertificate by deleting the SCT list extension from the final certificate.
func precertificateTBSWithoutSignedCertificateTimestampList(rawTBS []byte) ([]byte, error) {
	var tbs asn1.RawValue
	rest, err := asn1.Unmarshal(rawTBS, &tbs)
	if err != nil || len(rest) != 0 {
		return nil, fmt.Errorf("%w: the TBS certificate is no single DER value", errSignedCertificateTimestampUntrusted)
	}
	var rebuilt []byte
	removed := false
	for elements := tbs.Bytes; len(elements) > 0; {
		var element asn1.RawValue
		if elements, err = asn1.Unmarshal(elements, &element); err != nil {
			return nil, fmt.Errorf("%w: TBS certificate element: %w", errSignedCertificateTimestampUntrusted, err)
		}
		rebuiltElement, found, err := tbsElementWithoutSignedCertificateTimestampList(element)
		if err != nil {
			return nil, err
		}
		rebuilt = append(rebuilt, rebuiltElement...)
		removed = removed || found
	}
	if !removed {
		return nil, fmt.Errorf("%w: the TBS certificate carries no SCT list", errSignedCertificateTimestampUntrusted)
	}

	return derConstructedValue(derSequenceIdentifier, rebuilt), nil
}

func tbsElementWithoutSignedCertificateTimestampList(element asn1.RawValue) ([]byte, bool, error) {
	if element.Class != asn1.ClassContextSpecific || element.Tag != 3 {
		return element.FullBytes, false, nil
	}
	kept, found, err := extensionsWithoutSignedCertificateTimestampList(element.Bytes)
	if err != nil || len(kept) == 0 {
		return nil, found, err
	}

	return derConstructedValue(derExplicitExtensionsIdentifier, derConstructedValue(derSequenceIdentifier, kept)), found, nil
}

func extensionsWithoutSignedCertificateTimestampList(explicitExtensions []byte) ([]byte, bool, error) {
	var extensions asn1.RawValue
	if _, err := asn1.Unmarshal(explicitExtensions, &extensions); err != nil {
		return nil, false, fmt.Errorf("%w: TBS certificate extensions: %w", errSignedCertificateTimestampUntrusted, err)
	}
	var kept []byte
	found := false
	for remaining := extensions.Bytes; len(remaining) > 0; {
		var extension asn1.RawValue
		var err error
		if remaining, err = asn1.Unmarshal(remaining, &extension); err != nil {
			return nil, false, fmt.Errorf("%w: TBS certificate extension: %w", errSignedCertificateTimestampUntrusted, err)
		}
		var oid asn1.ObjectIdentifier
		if _, err := asn1.Unmarshal(extension.Bytes, &oid); err != nil {
			return nil, false, fmt.Errorf("%w: TBS certificate extension OID: %w", errSignedCertificateTimestampUntrusted, err)
		}
		if oid.Equal(signedCertificateTimestampListExtensionOID) {
			found = true

			continue
		}
		kept = append(kept, extension.FullBytes...)
	}

	return kept, found, nil
}

type fulcioIdentityExtensions struct {
	issuerV1, issuerV2                          string
	hasIssuerV1, hasIssuerV2                    bool
	sourceRepositoryURI, sourceRepositoryDigest string
}

// Fulcio stores extensions 1.3.6.1.4.1.57264.1.1 through .1.6 as raw strings and .1.8 onwards as DER UTF8Strings.
func parseFulcioIdentityExtensions(leaf *x509.Certificate) (fulcioIdentityExtensions, error) {
	var extensions fulcioIdentityExtensions
	for _, extension := range leaf.Extensions {
		var err error
		switch {
		case extension.Id.Equal(fulcioIssuerV1ExtensionOID):
			extensions.issuerV1, extensions.hasIssuerV1 = string(extension.Value), true
		case extension.Id.Equal(fulcioIssuerV2ExtensionOID):
			extensions.issuerV2, err = parseFulcioDERUTF8StringExtension(extension.Value, extension.Id)
			extensions.hasIssuerV2 = true
		case extension.Id.Equal(fulcioSourceRepositoryURIExtensionOID):
			extensions.sourceRepositoryURI, err = parseFulcioDERUTF8StringExtension(extension.Value, extension.Id)
		case extension.Id.Equal(fulcioSourceRepositoryDigestExtensionOID):
			extensions.sourceRepositoryDigest, err = parseFulcioDERUTF8StringExtension(extension.Value, extension.Id)
		}
		if err != nil {
			return fulcioIdentityExtensions{}, err
		}
	}

	return extensions, nil
}

func parseFulcioDERUTF8StringExtension(value []byte, oid asn1.ObjectIdentifier) (string, error) {
	var decoded string
	rest, err := asn1.UnmarshalWithParams(value, &decoded, "utf8")
	if err != nil || len(rest) != 0 {
		return "", fmt.Errorf("%w: extension %s is no DER UTF8String", errFulcioSignerIdentityMismatch, oid)
	}

	return decoded, nil
}

func (extensions fulcioIdentityExtensions) oidcIssuer() (string, error) {
	switch {
	case extensions.hasIssuerV1 && extensions.hasIssuerV2 && extensions.issuerV1 != extensions.issuerV2:
		return "", fmt.Errorf("%w: issuer extensions name %s and %s", errFulcioSignerIdentityMismatch, extensions.issuerV1, extensions.issuerV2)
	case extensions.hasIssuerV2:
		return extensions.issuerV2, nil
	default:
		return extensions.issuerV1, nil
	}
}

func verifyFulcioSignerIdentity(leaf *x509.Certificate, expectation githubReleaseAttestationExpectation) error {
	if len(leaf.URIs) != 1 || len(leaf.EmailAddresses) != 0 || len(leaf.DNSNames) != 0 || len(leaf.IPAddresses) != 0 {
		return fmt.Errorf("%w: the leaf must name exactly one URI", errFulcioSignerIdentityMismatch)
	}
	extensions, err := parseFulcioIdentityExtensions(leaf)
	if err != nil {
		return err
	}
	issuer, err := extensions.oidcIssuer()
	if err != nil {
		return err
	}
	for _, check := range []struct{ name, actual, expected string }{
		{"SAN", leaf.URIs[0].String(), expectation.workflowSubjectAlternativeName},
		{"OIDC issuer", issuer, githubActionsOIDCIssuer},
		{"source repository", extensions.sourceRepositoryURI, expectation.sourceRepositoryURI},
		{"source repository digest", extensions.sourceRepositoryDigest, expectation.sourceRepositoryDigest},
	} {
		if check.actual != check.expected {
			return fmt.Errorf("%w: %s %q, want %q", errFulcioSignerIdentityMismatch, check.name, check.actual, check.expected)
		}
	}

	return nil
}
