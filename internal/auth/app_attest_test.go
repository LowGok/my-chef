package auth

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
)

const appAttestFixtureID = "TESTTEAM01.dev.mychef.app"

type appAttestFixture struct {
	root        *x509.Certificate
	key         *ecdsa.PrivateKey
	keyID       [32]byte
	clientHash  [32]byte
	attestation []byte
	now         time.Time
}

func appAttestCBOR(t *testing.T, v any) []byte {
	t.Helper()
	data, err := cbor.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func appAttestFixtureKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func appAttestFixtureCertificate(t *testing.T, template, parent *x509.Certificate, public *ecdsa.PublicKey, signer *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, template, parent, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func newAppAttestFixture(t *testing.T) appAttestFixture {
	t.Helper()
	return newAppAttestFixtureForChallenge(t, sha256.Sum256([]byte("disposable fixture bootstrap")))
}

func newAppAttestFixtureForChallenge(t *testing.T, clientHash [32]byte) appAttestFixture {
	t.Helper()
	return newAppAttestFixtureForKey(t, clientHash, appAttestFixtureKey(t))
}

func appAttestFixtureKeyID(t *testing.T, key *ecdsa.PrivateKey) [32]byte {
	t.Helper()
	point, err := key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(point.Bytes())
}

func newAppAttestFixtureForKey(t *testing.T, clientHash [32]byte, key *ecdsa.PrivateKey) appAttestFixture {
	t.Helper()
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rootKey, intermediateKey := appAttestFixtureKey(t), appAttestFixtureKey(t)
	template := func(serial int64, name string, ca bool) *x509.Certificate {
		cert := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: at.Add(-time.Hour), NotAfter: at.Add(time.Hour), BasicConstraintsValid: true, IsCA: ca,
			KeyUsage: x509.KeyUsageDigitalSignature,
		}
		if ca {
			cert.KeyUsage |= x509.KeyUsageCertSign
		}
		return cert
	}
	rootTemplate := template(1, "Local App Attest test root", true)
	root := appAttestFixtureCertificate(t, rootTemplate, rootTemplate, &rootKey.PublicKey, rootKey)
	intermediate := appAttestFixtureCertificate(t, template(2, "Local App Attest test intermediate", true),
		root, &intermediateKey.PublicKey, rootKey)
	leaf := template(3, "Local disposable attested key", false)
	point, err := key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	uncompressed := point.Bytes()
	keyID := sha256.Sum256(uncompressed)
	appID := sha256.Sum256([]byte(appAttestFixtureID))
	// The production AAGUID and credential data follow the common header.
	authData := append(append([]byte{}, appID[:]...), 0x40, 0, 0, 0, 0)
	authData = append(authData, []byte("appattest")...)
	authData = append(authData, 0, 0, 0, 0, 0, 0, 0, 0, 32)
	authData = append(authData, keyID[:]...)
	authData = append(authData, appAttestCBOR(t, map[int]any{
		1: 2, 3: -7, -1: 1, -2: uncompressed[1:33], -3: uncompressed[33:],
	})...)
	authData = append(authData, appAttestCBOR(t, map[string]any{
		"apple_validation_category_01": []byte{2, 0, 0, 0}, "apple_bundle_version_01": "41",
	})...)
	nonce := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	encodedNonce, err := asn1.Marshal(struct {
		Nonce []byte `asn1:"explicit,tag:1"`
	}{Nonce: nonce[:]})
	if err != nil {
		t.Fatal(err)
	}
	leaf.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 8, 2}, Value: encodedNonce}}
	credential := appAttestFixtureCertificate(t, leaf, intermediate, &key.PublicKey, intermediateKey)
	encoded := appAttestCBOR(t, map[string]any{
		"fmt":      "apple-appattest",
		"attStmt":  map[string]any{"x5c": [][]byte{credential.Raw, intermediate.Raw}, "receipt": []byte("fixture receipt")},
		"authData": authData,
	})
	return appAttestFixture{root: root, key: key, keyID: keyID, clientHash: clientHash, attestation: encoded, now: at}
}

func (f appAttestFixture) assertion(t *testing.T, clientHash [32]byte, counter uint32, flags byte, metadata, hashNonce bool) []byte {
	t.Helper()
	appID := sha256.Sum256([]byte(appAttestFixtureID))
	authData := append(append([]byte{}, appID[:]...), flags, 0, 0, 0, 0)
	binary.BigEndian.PutUint32(authData[33:37], counter)
	if metadata {
		authData = append(authData, appAttestCBOR(t, map[string]any{
			"apple_validation_category_01": uint32(4), "apple_bundle_version_01": "42",
		})...)
	}
	nonce := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	if hashNonce {
		nonce = sha256.Sum256(nonce[:])
	}
	signature, err := ecdsa.SignASN1(rand.Reader, f.key, nonce[:])
	if err != nil {
		t.Fatal(err)
	}
	return appAttestCBOR(t, map[string]any{"signature": signature, "authenticatorData": authData})
}

func TestAppAttestVerifiesCoherentRegistrationAndFreshAssertion(t *testing.T) {
	f := newAppAttestFixture(t)
	verifier, err := newAppAttestVerifier(f.root, appAttestFixtureID, true)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := verifier.VerifyAttestation(f.attestation, f.clientHash, f.keyID, f.now)
	if err != nil || len(registration.PublicKeyDER) == 0 {
		t.Fatal("coherent attestation was not verified", err)
	}
	actionHash := sha256.Sum256([]byte("next disposable handoff bootstrap"))
	assertion := f.assertion(t, actionHash, 3, 0xc0, true, true)
	current, err := verifier.VerifyAssertion(assertion, actionHash, registration.PublicKeyDER, 1)
	if err != nil || current.Counter != 3 || current.Release == nil ||
		current.Release.Category != 4 || current.Release.BundleVersion != "42" {
		t.Fatal("fresh assertion did not report signed current build", err)
	}
	legacy, err := verifier.VerifyAssertion(f.assertion(t, actionHash, 4, 0, false, true), actionHash, registration.PublicKeyDER, current.Counter)
	if err != nil || legacy.Release != nil || legacy.Counter != 4 {
		t.Fatal("legacy assertion invented signing metadata or failed base authentication", err)
	}
	// Change the envelope map count and append a repeated key to otherwise
	// valid signed bytes. Either occurrence of the signature would verify.
	duplicateField := append(bytes.Clone(assertion), appAttestCBOR(t, "signature")...)
	var signed map[string][]byte
	if err := cbor.Unmarshal(assertion, &signed); err != nil {
		t.Fatal(err)
	}
	duplicateField = append(duplicateField, appAttestCBOR(t, signed["signature"])...)
	if duplicateField[0] != 0xa2 {
		t.Fatal("fixture envelope is not a two-member map")
	}
	duplicateField[0] = 0xa3
	wrongApp, err := newAppAttestVerifier(f.root, "TESTTEAM01.dev.mychef.wrong", true)
	if err != nil {
		t.Fatal(err)
	}
	for name, reject := range map[string]func() error{
		"wrong registration nonce": func() error {
			_, err := verifier.VerifyAttestation(f.attestation, actionHash, f.keyID, f.now)
			return err
		},
		"expired chain": func() error {
			_, err := verifier.VerifyAttestation(f.attestation, f.clientHash, f.keyID, f.now.Add(2*time.Hour))
			return err
		},
		"wrong credential id": func() error {
			_, err := verifier.VerifyAttestation(f.attestation, f.clientHash, actionHash, f.now)
			return err
		},
		"assertion has wrong challenge": func() error {
			_, err := verifier.VerifyAssertion(assertion, f.clientHash, registration.PublicKeyDER, 1)
			return err
		},
		"assertion has unflagged extensions": func() error {
			_, err := verifier.VerifyAssertion(f.assertion(t, actionHash, 4, 0, true, true), actionHash, registration.PublicKeyDER, 1)
			return err
		},
		"assertion is missing flagged extensions": func() error {
			_, err := verifier.VerifyAssertion(f.assertion(t, actionHash, 4, 0x80, false, true), actionHash, registration.PublicKeyDER, 1)
			return err
		},
		"assertion signature treats nonce as prehashed": func() error {
			_, err := verifier.VerifyAssertion(f.assertion(t, actionHash, 4, 0xc0, true, false), actionHash, registration.PublicKeyDER, 1)
			return err
		},
		"counter replay": func() error {
			_, err := verifier.VerifyAssertion(assertion, actionHash, registration.PublicKeyDER, 3)
			return err
		},
		"trailing CBOR": func() error {
			_, err := verifier.VerifyAssertion(append(bytes.Clone(assertion), 0x00), actionHash, registration.PublicKeyDER, 1)
			return err
		},
		"duplicate CBOR member": func() error {
			_, err := verifier.VerifyAssertion(duplicateField, actionHash, registration.PublicKeyDER, 1)
			return err
		},
		"wrong app identity": func() error {
			_, err := wrongApp.VerifyAttestation(f.attestation, f.clientHash, f.keyID, f.now)
			return err
		},
		"foreign root": func() error {
			foreign := newAppAttestFixture(t)
			_, err := verifier.VerifyAttestation(foreign.attestation, foreign.clientHash, foreign.keyID, f.now)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := reject(); !errors.Is(err, ErrAppAttest) {
				t.Fatal("invalid proof was not rejected generically", err)
			}
		})
	}
}

func TestAppAttestProductionRootIsPinned(t *testing.T) {
	v, err := NewAppAttestVerifier(appAttestFixtureID, true)
	if err != nil || v == nil {
		t.Fatal("Apple App Attest trust root is invalid", err)
	}
}
