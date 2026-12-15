package auth

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"strings"
	"time"

	"github.com/fxamacker/cbor/v2"
)

var ErrAppAttest = errors.New("invalid Apple app attestation")

//go:embed apple-app-attestation-root-ca.crt
var appleAppAttestationRootPEM []byte

// The DER fingerprint is from Apple's App Attestation root in Apple Private PKI.
const appleAppAttestationRootFingerprint = "1cb9823ba28ba6ad2d33a006941de2ae4f513ef1d4e831b9f7e0fa7b6242c932"
const appAttestProductionAAGUID = "appattest\x00\x00\x00\x00\x00\x00\x00"
const appAttestMaxObject = 16 * 1024
const appAttestHeaderLength = 37
const appAttestCredentialFlag = 0x40
const appAttestExtensionFlag = 0x80

var appAttestNonceOID = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 8, 2}

// AppAttestRelease holds release fields reported by a verified assertion.
// Older authenticator data can omit them. Registration enrolls a device key;
// independently verified assertion metadata is required for build policy.
type AppAttestRelease struct {
	Category      uint32
	BundleVersion string
}

type AppAttestRegistration struct {
	PublicKeyDER []byte
}

type AppAttestAssertion struct {
	Counter uint32
	Release *AppAttestRelease
}

// AppAttestVerifier verifies the protocol signature only. The caller must
// consume a server challenge, store the registered key under its app and
// device scope, and atomically advance the stored assertion counter.
type AppAttestVerifier struct {
	appIDHash [sha256.Size]byte
	aaguid    string
	roots     *x509.CertPool
	decoder   cbor.DecMode
}

func NewAppAttestVerifier(appID string, production bool) (*AppAttestVerifier, error) {
	block, rest := pem.Decode(appleAppAttestationRootPEM)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, ErrAppAttest
	}
	fingerprint := sha256.Sum256(block.Bytes)
	if hex.EncodeToString(fingerprint[:]) != appleAppAttestationRootFingerprint {
		return nil, ErrAppAttest
	}
	root, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, ErrAppAttest
	}
	return newAppAttestVerifier(root, appID, production)
}

func newAppAttestVerifier(root *x509.Certificate, appID string, production bool) (*AppAttestVerifier, error) {
	prefix, bundle, ok := strings.Cut(appID, ".")
	if !ok || prefix == "" || bundle == "" || root == nil || !root.IsCA {
		return nil, ErrAppAttest
	}
	decoder, err := (cbor.DecOptions{
		DupMapKey: cbor.DupMapKeyEnforcedAPF, IndefLength: cbor.IndefLengthForbidden,
		TagsMd: cbor.TagsForbidden, ExtraReturnErrors: cbor.ExtraDecErrorUnknownField,
		MaxNestedLevels: 8, MaxArrayElements: 16, MaxMapPairs: 16,
	}).DecMode()
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	aaguid := "appattestdevelop"
	if production {
		aaguid = appAttestProductionAAGUID
	}
	return &AppAttestVerifier{appIDHash: sha256.Sum256([]byte(appID)), aaguid: aaguid, roots: roots, decoder: decoder}, nil
}

func (v *AppAttestVerifier) VerifyAttestation(object []byte, clientDataHash, keyID [32]byte, now time.Time) (AppAttestRegistration, error) {
	var result AppAttestRegistration
	var envelope struct {
		Format    string `cbor:"fmt"`
		Statement struct {
			Chain   [][]byte `cbor:"x5c"`
			Receipt []byte   `cbor:"receipt"`
		} `cbor:"attStmt"`
		AuthData []byte `cbor:"authData"`
	}
	if len(object) > appAttestMaxObject || clientDataHash == [32]byte{} || keyID == [32]byte{} || now.IsZero() ||
		v.decoder.Unmarshal(object, &envelope) != nil || envelope.Format != "apple-appattest" ||
		len(envelope.Statement.Chain) != 2 || len(envelope.Statement.Receipt) == 0 {
		return result, ErrAppAttest
	}
	leaf, key, err := v.verifyChain(envelope.Statement.Chain, now)
	if err != nil {
		return result, err
	}
	nonce := appAttestNonce(envelope.AuthData, clientDataHash)
	if !appAttestCertificateNonce(leaf, nonce) {
		return result, ErrAppAttest
	}
	authData := envelope.AuthData
	flags, counter, err := v.authenticatorHeader(authData)
	if err != nil || counter != 0 || flags&appAttestCredentialFlag == 0 || len(authData) < 87 ||
		string(authData[37:53]) != v.aaguid || binary.BigEndian.Uint16(authData[53:55]) != 32 ||
		!bytes.Equal(authData[55:87], keyID[:]) {
		return result, ErrAppAttest
	}
	point, err := key.ECDH()
	if err != nil {
		return result, ErrAppAttest
	}
	pointBytes := point.Bytes()
	if sha256.Sum256(pointBytes) != keyID {
		return result, ErrAppAttest
	}
	extensions, err := v.verifyCredentialKey(authData[87:], pointBytes)
	if err != nil {
		return result, err
	}
	if _, err := v.releaseMetadata(extensions, flags); err != nil {
		return result, err
	}
	return AppAttestRegistration{PublicKeyDER: leaf.RawSubjectPublicKeyInfo}, nil
}

func (v *AppAttestVerifier) VerifyAssertion(object []byte, clientDataHash [32]byte, publicKeyDER []byte, previousCounter uint32) (AppAttestAssertion, error) {
	var result AppAttestAssertion
	var envelope struct {
		Signature []byte `cbor:"signature"`
		AuthData  []byte `cbor:"authenticatorData"`
	}
	if len(object) > appAttestMaxObject || clientDataHash == [32]byte{} || len(publicKeyDER) > 1024 ||
		v.decoder.Unmarshal(object, &envelope) != nil || len(envelope.Signature) > 80 {
		return result, ErrAppAttest
	}
	flags, counter, err := v.authenticatorHeader(envelope.AuthData)
	if err != nil || counter <= previousCounter {
		return result, ErrAppAttest
	}
	// Apple assertions can set the AT bit without carrying credential data.
	// Their extensions start after the assertion header and require the ED bit.
	extensions := envelope.AuthData[appAttestHeaderLength:]
	if (len(extensions) != 0) != (flags&appAttestExtensionFlag != 0) {
		return result, ErrAppAttest
	}
	public, err := x509.ParsePKIXPublicKey(publicKeyDER)
	if err != nil {
		return result, ErrAppAttest
	}
	key, ok := public.(*ecdsa.PublicKey)
	nonce := appAttestNonce(envelope.AuthData, clientDataHash)
	// Apple's ECDSA-with-SHA-256 assertion signs the nonce as a message.
	signatureDigest := sha256.Sum256(nonce[:])
	if !ok || key.Curve != elliptic.P256() || !ecdsa.VerifyASN1(key, signatureDigest[:], envelope.Signature) {
		return result, ErrAppAttest
	}
	release, err := v.releaseMetadata(extensions, flags)
	if err != nil {
		return result, err
	}
	return AppAttestAssertion{Counter: counter, Release: release}, nil
}

func (v *AppAttestVerifier) verifyChain(chain [][]byte, now time.Time) (*x509.Certificate, *ecdsa.PublicKey, error) {
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil || leaf.IsCA {
		return nil, nil, ErrAppAttest
	}
	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, nil, ErrAppAttest
	}
	issuer, err := x509.ParseCertificate(chain[1])
	if err != nil || !issuer.IsCA {
		return nil, nil, ErrAppAttest
	}
	intermediates := x509.NewCertPool()
	intermediates.AddCert(issuer)
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots: v.roots, Intermediates: intermediates, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil || len(chains) != 1 || len(chains[0]) != 3 || !chains[0][1].Equal(issuer) {
		return nil, nil, ErrAppAttest
	}
	return leaf, key, nil
}

func appAttestNonce(authData []byte, clientDataHash [32]byte) [32]byte {
	// Copy the input so the caller's authenticator data is never modified.
	data := make([]byte, 0, len(authData)+len(clientDataHash))
	data = append(data, authData...)
	return sha256.Sum256(append(data, clientDataHash[:]...))
}

func appAttestCertificateNonce(leaf *x509.Certificate, expected [32]byte) bool {
	for _, extension := range leaf.Extensions {
		if !extension.Id.Equal(appAttestNonceOID) {
			continue
		}
		var sequence, field asn1.RawValue
		remaining, err := asn1.Unmarshal(extension.Value, &sequence)
		if err != nil || len(remaining) != 0 || sequence.Class != asn1.ClassUniversal ||
			sequence.Tag != asn1.TagSequence || !sequence.IsCompound {
			return false
		}
		remaining, err = asn1.Unmarshal(sequence.Bytes, &field)
		if err != nil || len(remaining) != 0 || field.Class != asn1.ClassContextSpecific || field.Tag != 1 || !field.IsCompound {
			return false
		}
		var nonce []byte
		remaining, err = asn1.Unmarshal(field.Bytes, &nonce)
		return err == nil && len(remaining) == 0 && bytes.Equal(nonce, expected[:])
	}
	return false
}

func (v *AppAttestVerifier) authenticatorHeader(data []byte) (byte, uint32, error) {
	if len(data) < appAttestHeaderLength || len(data) > 2048 || !bytes.Equal(data[:32], v.appIDHash[:]) {
		return 0, 0, ErrAppAttest
	}
	return data[32], binary.BigEndian.Uint32(data[33:37]), nil
}

func (v *AppAttestVerifier) verifyCredentialKey(data, point []byte) ([]byte, error) {
	var fields map[int]cbor.RawMessage
	remaining, err := v.decoder.UnmarshalFirst(data, &fields)
	if err != nil || len(fields) != 5 {
		return nil, ErrAppAttest
	}
	for field, expected := range map[int]int{1: 2, 3: -7, -1: 1} {
		var value int
		if err := v.decoder.Unmarshal(fields[field], &value); err != nil || value != expected {
			return nil, ErrAppAttest
		}
	}
	var x, y []byte
	if v.decoder.Unmarshal(fields[-2], &x) != nil || v.decoder.Unmarshal(fields[-3], &y) != nil ||
		!bytes.Equal(x, point[1:33]) || !bytes.Equal(y, point[33:65]) {
		return nil, ErrAppAttest
	}
	return remaining, nil
}

func (v *AppAttestVerifier) releaseMetadata(data []byte, flags byte) (*AppAttestRelease, error) {
	if len(data) == 0 && flags&appAttestExtensionFlag == 0 {
		return nil, nil
	}
	var fields map[string]cbor.RawMessage
	var release AppAttestRelease
	if err := v.decoder.Unmarshal(data, &fields); err != nil || len(fields) == 0 {
		return nil, ErrAppAttest
	}
	category := fields["apple_validation_category_01"]
	version := fields["apple_bundle_version_01"]
	if category == nil && version == nil {
		return nil, nil
	}
	if len(category) == 0 || v.decoder.Unmarshal(version, &release.BundleVersion) != nil ||
		release.BundleVersion == "" || len(release.BundleVersion) > 64 ||
		strings.ContainsAny(release.BundleVersion, "\x00\r\n\t") {
		return nil, ErrAppAttest
	}
	if category[0]>>5 == 2 {
		var encoded []byte
		if v.decoder.Unmarshal(category, &encoded) != nil || len(encoded) != 4 {
			return nil, ErrAppAttest
		}
		release.Category = binary.LittleEndian.Uint32(encoded)
	} else if v.decoder.Unmarshal(category, &release.Category) != nil {
		return nil, ErrAppAttest
	}
	if release.Category == 0 {
		return nil, ErrAppAttest
	}
	return &release, nil
}
