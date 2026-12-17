package billing

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"slices"
	"time"
)

//go:embed android_attestation_roots.pem
var androidAttestationPEM []byte

// These are the current Google Hardware Attestation CA certificates published at
// https://android.googleapis.com/attestation/root. Root changes require review.
const androidAttestationRSA = "cedb1cb6dc896ae5ec797348bce9286753c2b38ee71ce0fbe34a9a1248800dfc"
const androidAttestationEC = "6d9db4ce6c5c0b293166d08986e05774a8776ceb525d9e4329520de12ba4bcc0"

var (
	androidKeyDescriptionOID = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17}
	androidProvisioningOID   = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 30}
)

type AndroidKeyAttestationVerifier struct {
	play        *PlayIntegrityVerifier
	roots       *x509.CertPool
	factoryRoot *x509.Certificate
}

func NewAndroidKeyAttestationVerifier(play *PlayIntegrityVerifier) (*AndroidKeyAttestationVerifier, error) {
	if play == nil || play.cfg.Package != AppSandboxBundle || play.cfg.Scope == ([sha256.Size]byte{}) {
		return nil, ErrPurchaseBinding
	}
	roots := x509.NewCertPool()
	var factoryRoot *x509.Certificate
	remaining := bytes.TrimSpace(androidAttestationPEM)
	pins := map[string]bool{androidAttestationRSA: true, androidAttestationEC: true}
	for len(remaining) != 0 {
		block, rest := pem.Decode(remaining)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return nil, ErrStoreUnavailable
		}
		pin := sha256.Sum256(block.Bytes)
		key := hex.EncodeToString(pin[:])
		cert, err := x509.ParseCertificate(block.Bytes)
		if !pins[key] || err != nil || !cert.IsCA || !bytes.Equal(cert.RawIssuer, cert.RawSubject) || cert.CheckSignatureFrom(cert) != nil {
			return nil, ErrStoreUnavailable
		}
		roots.AddCert(cert)
		if key == androidAttestationRSA {
			factoryRoot = cert
		}
		delete(pins, key)
		remaining = bytes.TrimSpace(rest)
	}
	if len(pins) != 0 {
		return nil, ErrStoreUnavailable
	}
	return &AndroidKeyAttestationVerifier{play: play, roots: roots, factoryRoot: factoryRoot}, nil
}

// AndroidInstallation is key evidence from verified hardware attestation. It
// contains no raw attestation or Android device identifiers. Application and
// billing authority still come from the server's live session and journal.
type AndroidInstallation struct {
	id, scope, authority [sha256.Size]byte
	key                  *ecdsa.PublicKey
	serials              []string
	checked              time.Time
	expires              time.Time
}

func (i AndroidInstallation) ID() [sha256.Size]byte { return i.id }

// VerifyEnrollment accepts a leaf-first DER chain, optionally ending in the
// Google root. The caller must issue and durably consume the enrollment nonce.
func (v *AndroidKeyAttestationVerifier) VerifyEnrollment(chain [][]byte, challenge [sha256.Size]byte,
	status *AndroidAttestationStatus, now time.Time) (AndroidInstallation, error) {
	if v == nil || v.play == nil || v.roots == nil || len(chain) < 2 || len(chain) > 6 ||
		challenge == ([sha256.Size]byte{}) || now.IsZero() {
		return AndroidInstallation{}, ErrPurchaseBinding
	}
	if err := status.check(nil, now); err != nil {
		return AndroidInstallation{}, err
	}
	presented := make([]*x509.Certificate, 0, len(chain))
	for _, der := range chain {
		if len(der) == 0 || len(der) > 8<<10 {
			return AndroidInstallation{}, ErrPurchaseBinding
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil || cert.SerialNumber.Sign() <= 0 {
			return AndroidInstallation{}, ErrPurchaseBinding
		}
		presented = append(presented, cert)
	}
	// Some factory devices still include a previous self-signed certificate
	// for Google's same pinned RSA root key. Let the active anchor supply the
	// trust path, but keep the presented generation's serial for revocation.
	var olderRootSerial string
	last := presented[len(presented)-1]
	if root := v.factoryRoot; root != nil && !last.Equal(root) && last.IsCA &&
		bytes.Equal(last.RawSubject, root.RawSubject) && bytes.Equal(last.RawIssuer, root.RawSubject) &&
		bytes.Equal(last.RawSubjectPublicKeyInfo, root.RawSubjectPublicKeyInfo) && last.CheckSignatureFrom(root) == nil {
		presented[len(presented)-1] = root
		olderRootSerial = last.SerialNumber.Text(16)
	}
	leaf := presented[0]
	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() || leaf.IsCA || leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return AndroidInstallation{}, ErrPurchaseBinding
	}
	path := androidAttestationPath(presented, v.roots, now)
	factoryExpiry := path == nil
	if factoryExpiry {
		path = v.androidFactoryPath(presented, now)
	}
	if path == nil || !v.acceptsAndroidDescription(androidLeafKeyDescription(path), challenge) {
		return AndroidInstallation{}, ErrPurchaseBinding
	}
	i := AndroidInstallation{id: sha256.Sum256(leaf.RawSubjectPublicKeyInfo), key: key,
		scope: v.play.cfg.Scope, authority: v.play.authorityDigest, checked: now, expires: leaf.NotAfter}
	for n, cert := range path {
		i.serials = append(i.serials, cert.SerialNumber.Text(16))
		if (!factoryExpiry || n == len(path)-1) && cert.NotAfter.Before(i.expires) {
			i.expires = cert.NotAfter
		}
	}
	if olderRootSerial != "" {
		i.serials = append(i.serials, olderRootSerial)
	}
	if err := status.check(i.serials, now); err != nil {
		return AndroidInstallation{}, err
	}
	return i, nil
}

func androidAttestationPath(presented []*x509.Certificate, roots *x509.CertPool, now time.Time) []*x509.Certificate {
	intermediates := x509.NewCertPool()
	for _, cert := range presented[1:] {
		intermediates.AddCert(cert)
	}
	paths, err := presented[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	if err != nil {
		return nil
	}
	for _, path := range paths {
		if (len(path) == len(presented) || len(path) == len(presented)+1) &&
			slices.EqualFunc(path[:len(presented)], presented, (*x509.Certificate).Equal) {
			return path
		}
	}
	return nil
}

// Google documents expired factory attestation CA certificates under the older
// RSA root. Use the same signed path checks, relaxing only expired intermediate
// dates on that factory chain. Never apply the exception to remotely provisioned
// paths or to the app leaf or trust anchor.
func (v *AndroidKeyAttestationVerifier) androidFactoryPath(presented []*x509.Certificate, now time.Time) []*x509.Certificate {
	root := v.factoryRoot
	if root == nil {
		return nil
	}
	intermediates := presented[1:]
	if intermediates[len(intermediates)-1].Equal(root) {
		intermediates = intermediates[:len(intermediates)-1]
	}
	if len(intermediates) == 0 || intermediates[len(intermediates)-1].Subject.SerialNumber == "" {
		return nil
	}
	for _, cert := range presented {
		for _, ext := range cert.Extensions {
			if ext.Id.Equal(androidProvisioningOID) {
				return nil
			}
		}
	}
	validation := []*x509.Certificate{presented[0]}
	expired := false
	for _, cert := range intermediates {
		if !cert.IsCA || now.Before(cert.NotBefore) {
			return nil
		}
		candidate := *cert
		if now.After(cert.NotAfter) {
			// Only the validity read by Go's verifier changes. Raw and
			// RawTBSCertificate remain unaltered and are still authenticated.
			candidate.NotAfter = now
			expired = true
		}
		validation = append(validation, &candidate)
	}
	if !expired {
		return nil
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	if androidAttestationPath(validation, roots, now) == nil {
		return nil
	}
	// Retain the original signed certificates and their revocation serials.
	original := make([]*x509.Certificate, 0, len(intermediates)+2)
	original = append(original, presented[0])
	original = append(original, intermediates...)
	return append(original, root)
}

// The signed extension nearest to the root must describe the very key the
// app will use. An extending end entity may not supply its own replacement.
func androidLeafKeyDescription(path []*x509.Certificate) []byte {
	var description []byte
	provisioned := false
	for n, cert := range path {
		for _, ext := range cert.Extensions {
			switch {
			case ext.Id.Equal(androidKeyDescriptionOID):
				if n != 0 || description != nil {
					return nil
				}
				description = ext.Value
			case ext.Id.Equal(androidProvisioningOID):
				if n != 1 || provisioned {
					return nil
				}
				provisioned = true
			}
		}
	}
	return description
}

func (v *AndroidKeyAttestationVerifier) acceptsAndroidDescription(der []byte, expected [sha256.Size]byte) bool {
	var version, keyVersion int64
	var attestationLevel, keyLevel asn1.Enumerated
	var challenge, uniqueID []byte
	var software, hardware asn1.RawValue
	if len(der) > 8<<10 || !derSequence(der, &version, &attestationLevel, &keyVersion, &keyLevel,
		&challenge, &uniqueID, &software, &hardware) || !androidDescriptionVersion(version, keyVersion) ||
		!androidHardwareLevel(attestationLevel) || !androidHardwareLevel(keyLevel) ||
		!bytes.Equal(challenge, expected[:]) || len(uniqueID) != 0 {
		return false
	}
	sw, hw := androidAuthorizationList(software), androidAuthorizationList(hardware)
	if sw == nil || hw == nil || sw[600] != nil || hw[600] != nil {
		return false
	}
	for _, tag := range []int{1, 2, 3, 5, 10, 702, 704} {
		if sw[tag] != nil {
			return false
		}
	}
	if !androidOnlyInteger(hw[1], 2) || !androidInteger(hw[2], 3) ||
		!androidInteger(hw[3], 256) || !androidOnlyInteger(hw[5], 4) ||
		!androidInteger(hw[10], 1) || !androidInteger(hw[702], 0) || !androidVerifiedBoot(hw[704], version) {
		return false
	}
	app := sw[709]
	if hw[709] != nil {
		if app != nil {
			return false
		}
		app = hw[709]
	}
	return v.acceptsAndroidAppID(app)
}

func androidDescriptionVersion(description, key int64) bool {
	switch description {
	case 2:
		return key == 3
	case 3:
		return key == 4
	case 4:
		return key == 41
	case 100, 200, 300, 400, 500:
		return key == description
	}
	return false
}

func androidHardwareLevel(level asn1.Enumerated) bool {
	return level == 1 || level == 2 // Trusted Environment or StrongBox.
}

func androidAuthorizationList(value asn1.RawValue) map[int][]byte {
	if value.Class != asn1.ClassUniversal || value.Tag != asn1.TagSequence || !value.IsCompound {
		return nil
	}
	fields := make(map[int][]byte)
	data := value.Bytes
	for len(data) != 0 {
		var field asn1.RawValue
		left, err := asn1.Unmarshal(data, &field)
		if err != nil || field.Class != asn1.ClassContextSpecific || !field.IsCompound ||
			len(field.Bytes) == 0 || fields[field.Tag] != nil || len(fields) == 96 {
			return nil
		}
		fields[field.Tag] = field.Bytes
		data = left
	}
	return fields
}

func (v *AndroidKeyAttestationVerifier) acceptsAndroidAppID(authorization []byte) bool {
	var body []byte
	var packages, digests asn1.RawValue
	if !derOnly(authorization, &body) || !derSequence(body, &packages, &digests) ||
		!isDERSet(packages) || !isDERSet(digests) {
		return false
	}
	var row asn1.RawValue
	var name []byte
	var version int64
	if !derOnly(packages.Bytes, &row) || !derSequence(row.FullBytes, &name, &version) ||
		string(name) != v.play.cfg.Package || version != v.play.cfg.VersionCode {
		return false
	}
	certs := digests.Bytes
	if len(certs) == 0 {
		return false
	}
	var previous []byte
	for count := 0; len(certs) != 0; count++ {
		var parsed []byte
		left, err := asn1.Unmarshal(certs, &parsed)
		if err != nil || len(parsed) != sha256.Size || count >= len(v.play.cfg.Certificates) ||
			(previous != nil && bytes.Compare(previous, parsed) >= 0) ||
			!slices.Contains(v.play.cfg.Certificates, [sha256.Size]byte(parsed)) {
			return false
		}
		previous = parsed
		certs = left
	}
	return true
}

func androidVerifiedBoot(value []byte, version int64) bool {
	var bootKey, bootHash []byte
	var locked bool
	var mode asn1.Enumerated
	values := []any{&bootKey, &locked, &mode}
	if version >= 3 {
		values = append(values, &bootHash)
	}
	return derSequence(value, values...) && locked && mode == 0 && len(bootKey) != 0 &&
		(version < 3 || len(bootHash) != 0)
}

func androidInteger(value []byte, expected int) bool {
	var actual int
	return derOnly(value, &actual) && actual == expected
}

func androidOnlyInteger(value []byte, expected int) bool {
	var set asn1.RawValue
	return derOnly(value, &set) && isDERSet(set) && androidInteger(set.Bytes, expected)
}

func isDERSet(value asn1.RawValue) bool {
	return value.Class == asn1.ClassUniversal && value.Tag == asn1.TagSet && value.IsCompound
}

func derOnly(data []byte, out any) bool {
	left, err := asn1.Unmarshal(data, out)
	return err == nil && len(left) == 0
}

func derSequence(data []byte, values ...any) bool {
	var sequence asn1.RawValue
	if !derOnly(data, &sequence) || sequence.Class != asn1.ClassUniversal ||
		sequence.Tag != asn1.TagSequence || !sequence.IsCompound {
		return false
	}
	data = sequence.Bytes
	for _, out := range values {
		left, err := asn1.Unmarshal(data, out)
		if err != nil {
			return false
		}
		data = left
	}
	return len(data) == 0
}
