package billing

import (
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
	"sync"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
)

func TestAppleAttestationEnrollmentAuthenticatesAppAndBuild(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	newKey := func() *ecdsa.PrivateKey {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	cert := func(serial int64, parent *x509.Certificate, pub *ecdsa.PublicKey, issuer *ecdsa.PrivateKey,
		isCA bool, extensions []pkix.Extension) []byte {
		t.Helper()
		tmpl := x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "Synthetic attestation"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true,
			IsCA: isCA, KeyUsage: x509.KeyUsageDigitalSignature, ExtraExtensions: extensions}
		if isCA {
			tmpl.KeyUsage = x509.KeyUsageCertSign
		}
		if parent == nil {
			parent = &tmpl
		}
		data, err := x509.CreateCertificate(rand.Reader, &tmpl, parent, pub, issuer)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	readCert := func(data []byte) *x509.Certificate {
		t.Helper()
		got, err := x509.ParseCertificate(data)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	rootKey, issuerKey, appKey := newKey(), newKey(), newKey()
	root := readCert(cert(1, nil, &rootKey.PublicKey, rootKey, true, nil))
	issuerDER := cert(2, root, &issuerKey.PublicKey, rootKey, true, nil)
	issuer := readCert(issuerDER)
	roots := x509.NewCertPool()
	roots.AddCert(root)
	point, err := appKey.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	keyID := sha256.Sum256(point.Bytes())
	challenge := [32]byte{15, 98}
	encode := func(obj any) []byte {
		t.Helper()
		b, err := cbor.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	wire := func(app, build, environment string, category uint32, count uint32) []byte {
		t.Helper()
		var auth [87]byte
		appHash := sha256.Sum256([]byte(app))
		copy(auth[:32], appHash[:])
		auth[32] = 0x40 // Apple guide sample: extensions follow the key even with only AT set.
		binary.BigEndian.PutUint32(auth[33:37], count)
		copy(auth[37:53], environment)
		binary.BigEndian.PutUint16(auth[53:55], 32)
		copy(auth[55:], keyID[:])
		x, y := point.Bytes()[1:33], point.Bytes()[33:]
		payload := append(auth[:], encode(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})...)
		appleCategory := make([]byte, 4)
		binary.LittleEndian.PutUint32(appleCategory, category)
		payload = append(payload, encode(map[string]any{"apple_validation_category_01": appleCategory, "apple_bundle_version_01": build})...)
		client := sha256.Sum256(challenge[:])
		digest := sha256.Sum256(append(append([]byte(nil), payload...), client[:]...))
		extension, err := asn1.Marshal(struct {
			Nonce []byte `asn1:"tag:1,explicit"`
		}{Nonce: digest[:]})
		if err != nil {
			t.Fatal(err)
		}
		leaf := cert(3, issuer, &appKey.PublicKey, issuerKey, false, []pkix.Extension{
			{Id: asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 8, 2}, Value: extension},
		})
		return encode(map[string]any{"fmt": "apple-appattest", "authData": payload,
			"attStmt": map[string]any{"x5c": [][]byte{leaf, issuerDER}, "receipt": []byte("synthetic non-authority receipt")}})
	}
	v := AppleEnrollmentVerifier{AppID: fixtureAppleApp, Roots: roots, Build: AppleAttestBuildPolicy{Category: 2, Version: "8"}}
	payload := wire(fixtureAppleApp, "8", "appattest", 2, 0)
	if k, err := v.Verify(payload, challenge, keyID, now); err != nil || !k.Equal(&appKey.PublicKey) {
		t.Fatal("the valid app key was not authenticated", err)
	}
	fails := []struct {
		name string
		data []byte
	}{
		{"wrong app", wire("TEAM000000.example.other", "8", "appattest", 2, 0)},
		{"wrong version", wire(fixtureAppleApp, "7", "appattest", 2, 0)},
		{"wrong category", wire(fixtureAppleApp, "8", "appattest", 4, 0)},
		{"wrong environment", wire(fixtureAppleApp, "8", "appattestdevelop", 2, 0)},
		{"noninitial counter", wire(fixtureAppleApp, "8", "appattest", 2, 3)},
		{"trailing CBOR", append(append([]byte(nil), payload...), 0)},
	}
	for _, tc := range fails {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := v.Verify(tc.data, challenge, keyID, now); !errors.Is(err, ErrPurchaseBinding) {
				t.Fatal("untrusted enrollment accepted", err)
			}
		})
	}
	altered := challenge
	altered[0] ^= 1
	for _, tc := range []struct {
		verifier AppleEnrollmentVerifier
		input    [32]byte
		key      [32]byte
		now      time.Time
	}{
		{v, altered, keyID, now},
		{v, challenge, [32]byte{123}, now},
		{v, challenge, keyID, now.Add(2 * time.Hour)},
		{AppleEnrollmentVerifier{AppID: v.AppID, Roots: x509.NewCertPool(), Build: v.Build}, challenge, keyID, now},
	} {
		if _, err := tc.verifier.Verify(payload, tc.input, tc.key, tc.now); !errors.Is(err, ErrPurchaseBinding) {
			t.Fatal("untrusted key, challenge or certificate accepted", err)
		}
	}

	const family = "99998888777766665555444433332222"
	const other = "00112233445566778899aabbccddeeff"
	db, journal, _ := fixture(t)
	ctx := t.Context()
	registry := AppleCancellationRegistry{Journal: journal, Environment: Sandbox, Verifier: v}
	challenge, err = registry.BeginEnrollment(ctx, owner, family, now)
	if err != nil {
		t.Fatal(err)
	}
	object := wire(fixtureAppleApp, "8", "appattest", 2, 0)
	clock := func() time.Time { return now.Add(time.Minute) }
	if err := registry.Enroll(ctx, owner, other, challenge, keyID, object, liveNativeTestSession, clock); err == nil {
		t.Fatal("another installation used the enrollment challenge")
	}
	if err := registry.Enroll(ctx, owner, family, challenge, keyID, object,
		func(func() error) error { return ErrPurchaseBinding }, clock); err == nil {
		t.Fatal("a signed-out installation enrolled its key")
	}
	if err := registry.Enroll(ctx, owner, family, challenge, keyID, object, liveNativeTestSession,
		func() time.Time { return now.Add(appleEnrollmentLifetime) }); err == nil {
		t.Fatal("an expired enrollment challenge was accepted")
	}
	if err := registry.Enroll(ctx, owner, family, challenge, keyID, object, liveNativeTestSession, clock); err != nil {
		t.Fatal(err)
	}
	if err := registry.Enroll(ctx, owner, family, challenge, keyID, object, liveNativeTestSession, clock); err == nil {
		t.Fatal("the enrollment proof was accepted twice")
	}
	challenge, err = registry.BeginEnrollment(ctx, other, family, now)
	if err != nil {
		t.Fatal(err)
	}
	object = wire(fixtureAppleApp, "8", "appattest", 2, 0)
	if err := registry.Enroll(ctx, other, family, challenge, keyID, object, liveNativeTestSession, clock); err == nil {
		t.Fatal("the same verified key moved to another account")
	}

	enrolled, err := registry.EnrolledInstance(ctx, owner, family)
	if err != nil || enrolled != keyID {
		t.Fatal("the original installation lost its verified key", err)
	}
	changedPolicy := registry
	changedPolicy.Verifier.Build.Version = "9"
	if _, err := changedPolicy.EnrolledInstance(ctx, owner, family); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("a changed build inherited the old key enrollment", err)
	}
	if _, err := registry.EnrolledInstance(ctx, owner, other); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("a sibling acquired the original installation's key", err)
	}

	attempt, err := journal.ReserveNative(ctx, owner, family, Sandbox, Apple, Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	cancel, err := journal.LaunchForNativeCancellation(ctx, attempt, owner, family, enrolled, now)
	if err != nil {
		t.Fatal(err)
	}
	assertion := fixtureAppleAssertion(t, appKey, fixtureAppleApp, cancel, 1, v.Build)
	authorize := AppleCancellationVerifier{AppID: v.AppID, Keys: registry, Build: v.Build}
	// Two requests using the same signed Apple counter can both observe the
	// original key but only one can complete the checkout.
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			results <- journal.CompleteNativeCancellation(ctx, cancel, assertion, authorize, liveNativeTestSession, clock)
		})
	}
	wg.Wait()
	close(results)
	success := 0
	for result := range results {
		if result == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("verified cancellation succeeded %d times; want 1", success)
	}
	restarted, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	registry.Journal = restarted
	saved, err := registry.CancellationCredential(ctx, cancel)
	if err != nil || saved.Count != 1 || saved.Point != [65]byte(point.Bytes()) {
		t.Fatal("the replay counter did not survive restart", err)
	}
	authorize.Keys = registry
	if err := authorize.VerifyCancellation(ctx, cancel, assertion); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("a restarted runtime reused an old Apple signature counter", err)
	}

	t.Run("same session must allow newly approved build enrollment", func(t *testing.T) {
		current := changedPolicy
		current.Journal = restarted
		if _, err := current.EnrolledInstance(ctx, owner, family); !errors.Is(err, ErrPurchaseBinding) {
			t.Fatal("Build 9 inherited Build 8 enrollment", err)
		}
		if _, err := registry.EnrolledInstance(ctx, owner, family); err != nil {
			t.Fatal("Build 8 control enrollment was absent", err)
		}
		if _, err := current.BeginEnrollment(ctx, owner, other, now.Add(2*time.Minute)); err != nil {
			t.Fatal("fresh session control could not obtain a Build 9 challenge", err)
		}
		challenge, err = current.BeginEnrollment(ctx, owner, family, now.Add(2*time.Minute))
		if err != nil || challenge == [32]byte{} {
			t.Fatalf("Build 9 could not start fresh enrollment in the retained session: %v", err)
		}
		if err := current.Enroll(ctx, owner, family, challenge, keyID, wire(fixtureAppleApp, "9", "appattest", 2, 0), liveNativeTestSession,
			func() time.Time { return now.Add(2 * time.Minute) }); err == nil {
			t.Fatal("Build 8 key ID moved into Build 9 scope")
		}
		appKey = newKey()
		point, err = appKey.PublicKey.ECDH()
		if err != nil {
			t.Fatal(err)
		}
		nextKey := sha256.Sum256(point.Bytes())
		// wire computes the expected Apple leaf certificate and nonce from
		// the fixture's current key ID and the exact still-unused challenge.
		oldKey := keyID
		keyID = nextKey
		proof := wire(fixtureAppleApp, "9", "appattest", 2, 0)
		if err := current.Enroll(ctx, owner, family, challenge, nextKey, proof, liveNativeTestSession,
			func() time.Time { return now.Add(2 * time.Minute) }); err != nil {
			t.Fatal("the current build could not enroll its fresh key", err)
		}
		if key, err := current.EnrolledInstance(ctx, owner, family); err != nil || key != nextKey {
			t.Fatal("new approval did not select the new enrollment", err)
		}
		if key, err := registry.EnrolledInstance(ctx, owner, family); err != nil || key != oldKey {
			t.Fatal("old approval lost its original enrollment", err)
		}
		if _, err := current.CancellationCredential(ctx, cancel); !errors.Is(err, ErrPurchaseBinding) {
			t.Fatal("new scope acquired the previous checkout cancellation key", err)
		}
		if _, err := current.BeginEnrollment(ctx, owner, family, now.Add(2*time.Minute)); !errors.Is(err, ErrUnresolved) {
			t.Fatal("second enrollment in the new scope was not refused", err)
		}
	})
	t.Run("public enrollment uses the original bearer and checkout decision", func(t *testing.T) {
		publicDB, _, _ := fixture(t)
		runtime, err := StartRuntime(ctx, publicDB)
		if err != nil {
			t.Fatal(err)
		}
		scope := sha256.Sum256([]byte("disposable Apple-approved release"))
		const app = "TEAM000000.dev.mychef.app"
		public, err := NewPublicAppleCheckout(runtime, app, "3", 1, scope)
		if err != nil {
			t.Fatal(err)
		}
		// Test the real verification operation under a disposable root.
		public.registry.Verifier.Roots = roots
		actor := PublicAppleActor{Owner: owner, Family: family, Access: sha256.Sum256([]byte("first bearer"))}
		if _, err := public.BeginEnrollment(ctx, actor, now); !errors.Is(err, ErrUnresolved) {
			t.Fatal("closed checkout issued an enrollment challenge", err)
		}
		if _, err := runtime.ChangePublicCheckout(ctx, 0, scope, true); err != nil {
			t.Fatal(err)
		}
		before, err := public.EnrollmentContext(ctx, actor)
		if err != nil || before.Registered || before.Slot == "" {
			t.Fatal("fresh installation context was invalid", err)
		}
		challenge, err = public.BeginEnrollment(ctx, actor, now)
		if err != nil {
			t.Fatal(err)
		}
		proof := wire(app, "3", "appattest", 4, 0)
		otherAccess := actor
		otherAccess.Access = sha256.Sum256([]byte("next bearer"))
		if err := public.Enroll(ctx, otherAccess, challenge, keyID, proof, liveNativeTestSession, clock); !errors.Is(err, ErrUnresolved) {
			t.Fatal("new bearer reused an enrollment challenge", err)
		}
		if err := public.Enroll(ctx, actor, challenge, keyID, proof, func(commit func() error) error {
			if _, err := runtime.ChangePublicCheckout(ctx, 1, [32]byte{}, false); err != nil {
				return err
			}
			return commit()
		}, clock); !errors.Is(err, ErrUnresolved) {
			t.Fatal("withdrawal before the enrollment write did not prevent registration", err)
		}
		if _, err := runtime.ChangePublicCheckout(ctx, 2, scope, true); err != nil {
			t.Fatal(err)
		}
		public, err = NewPublicAppleCheckout(runtime, app, "3", 3, scope)
		if err != nil {
			t.Fatal(err)
		}
		public.registry.Verifier.Roots = roots
		if err := public.Enroll(ctx, actor, challenge, keyID, proof, liveNativeTestSession, clock); !errors.Is(err, ErrUnresolved) {
			t.Fatal("reopened checkout accepted a prior revision's enrollment", err)
		}
		challenge, err = public.BeginEnrollment(ctx, otherAccess, now)
		if err != nil {
			t.Fatal(err)
		}
		proof = wire(app, "3", "appattest", 4, 0)
		if err := public.Enroll(ctx, otherAccess, challenge, keyID, proof, liveNativeTestSession, clock); err != nil {
			t.Fatal("current verified enrollment failed", err)
		}
		after, err := public.EnrollmentContext(ctx, actor)
		if err != nil || !after.Registered || after.Slot != before.Slot {
			t.Fatal("registered installation lost its slot after a checkout revision or bearer change", err)
		}
	})
}

func TestAppleAttestBuildMetadataRequiresExactSignedValues(t *testing.T) {
	policy := AppleAttestBuildPolicy{Category: 2, Version: "8"}
	for _, tc := range []struct {
		name     string
		flags    byte
		category any
		version  any
		want     bool
	}{
		{"published Apple wire layout", 0x40, []byte{2, 0, 0, 0}, "8", true},
		{"integer with extension flag", 0xc0, uint32(2), "8", true},
		{"another category", 0x40, []byte{4, 0, 0, 0}, "8", false},
		{"another build", 0x40, []byte{2, 0, 0, 0}, "7", false},
		{"short category bytes", 0x40, []byte{2}, "8", false},
		{"big endian bytes", 0x40, []byte{0, 0, 0, 2}, "8", false},
		{"numeric text", 0x40, "2", "8", false},
		{"numeric version", 0x40, []byte{2, 0, 0, 0}, uint32(8), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata, err := cbor.Marshal(map[string]any{
				"apple_validation_category_01": tc.category, "apple_bundle_version_01": tc.version,
			})
			if err != nil {
				t.Fatal(err)
			}
			if accepted := policy.accepts(tc.flags, metadata); accepted != tc.want {
				t.Fatalf("signed metadata accepted=%v, want %v", accepted, tc.want)
			}
			if policy.accepts(tc.flags, append(metadata, 0)) {
				t.Fatal("trailing bytes were accepted")
			}
		})
	}
	if policy.accepts(0x40, nil) || policy.accepts(0xc0, nil) {
		t.Fatal("an exact-build policy accepted absent signed metadata")
	}
}
