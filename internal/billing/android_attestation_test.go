package billing

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"math/big"
	"net/http"
	"testing"
	"time"
)

func TestAndroidInstallationRequiresPinnedHardwareAndExactRelease(t *testing.T) {
	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	challenge := sha256.Sum256([]byte("disposable enrolment challenge"))
	signer := sha256.Sum256([]byte("disposable Play app signer"))
	scope := sha256.Sum256([]byte("disposable release"))
	play, err := NewPlayIntegrityVerifier(PlayIntegrityConfig{
		Package: AppSandboxBundle, VersionCode: 49, Certificates: [][32]byte{signer}, Scope: scope,
		AccessToken: func(context.Context) (string, error) { return "", ErrStoreUnavailable },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewAndroidKeyAttestationVerifier(play); err != nil {
		t.Fatal("configured Google root pins did not verify", err)
	}
	root, rootKey := androidFixtureCertificate(t, now, 1, nil, nil, true)
	ca, caKey := androidFixtureCertificate(t, now, 2, root, rootKey, true)
	pool := x509.NewCertPool()
	pool.AddCert(root)
	verifier := &AndroidKeyAttestationVerifier{play: play, roots: pool}
	fresh := &AndroidAttestationStatus{until: now.Add(time.Hour), observed: now, serials: map[string]bool{}}

	base := androidKeyDescriptionFixture{
		challenge: challenge, app: AppSandboxBundle, code: 49, signer: signer,
		attestationLevel: 1, keyLevel: 1, locked: true,
	}
	for name, modify := range map[string]func(*androidKeyDescriptionFixture){
		"software attestation": func(v *androidKeyDescriptionFixture) { v.attestationLevel = 0 },
		"software key":         func(v *androidKeyDescriptionFixture) { v.keyLevel = 0 },
		"unlocked":             func(v *androidKeyDescriptionFixture) { v.locked = false },
		"unverified boot":      func(v *androidKeyDescriptionFixture) { v.bootState = 2 },
		"wrong challenge":      func(v *androidKeyDescriptionFixture) { v.challenge[0] ^= 1 },
		"wrong package":        func(v *androidKeyDescriptionFixture) { v.app = "example.other" },
		"wrong version":        func(v *androidKeyDescriptionFixture) { v.code++ },
		"wrong app signer":     func(v *androidKeyDescriptionFixture) { v.signer[0] ^= 1 },
		"non-generated key":    func(v *androidKeyDescriptionFixture) { v.origin = 2 },
		"duplicate tag":        func(v *androidKeyDescriptionFixture) { v.duplicate = true },
		"unique ID requested":  func(v *androidKeyDescriptionFixture) { v.unique = []byte("fixture-id") },
	} {
		t.Run(name, func(t *testing.T) {
			f := base
			modify(&f)
			leaf, _ := androidFixtureCertificate(t, now, 3, ca, caKey, false, f.extension(t))
			if _, err := verifier.VerifyEnrollment([][]byte{leaf.Raw, ca.Raw}, challenge, fresh, now); !errors.Is(err, ErrPurchaseBinding) {
				t.Fatalf("unexpected attestation result %v", err)
			}
		})
	}
	leaf, private := androidFixtureCertificate(t, now, 3, ca, caKey, false, base.extension(t))
	chain := [][]byte{leaf.Raw, ca.Raw, root.Raw}
	install, err := verifier.VerifyEnrollment(chain, challenge, fresh, now)
	if err != nil || install.ID() != sha256.Sum256(leaf.RawSubjectPublicKeyInfo) {
		t.Fatal("could not enroll exact installed signing key", err)
	}
	// A genuine attestation on a different signing key does not authorize an
	// optionally appended end entity.
	badParent, parentKey := androidFixtureCertificate(t, now, 4, ca, caKey, true, base.extension(t))
	badLeaf, _ := androidFixtureCertificate(t, now, 5, badParent, parentKey, false, base.extension(t))
	if _, err := verifier.VerifyEnrollment([][]byte{badLeaf.Raw, badParent.Raw, ca.Raw}, challenge, fresh, now); err == nil {
		t.Fatal("an appended key impersonated the nearest attested certificate")
	}
	otherRoot, _ := androidFixtureCertificate(t, now, 6, nil, nil, true)
	if _, err := verifier.VerifyEnrollment([][]byte{leaf.Raw, ca.Raw, otherRoot.Raw}, challenge, fresh, now); err == nil {
		t.Fatal("a mixed claimed chain was accepted")
	}

	proof := PlayInstallationProof{
		Action: PlayInstallationLaunch, Installation: install.ID(), Challenge: challenge, Scope: scope,
		Session: sha256.Sum256([]byte("disposable authenticated session")),
		Owner:   "a1b23456789abcdef0123456789abcde", Family: "b2b23456789abcdef0123456789abcde",
		Attempt: "12345678-9abc-4def-8123-456789abcdef", Binding: "06344234-1abc-4194-9532-455858ab267c",
		Environment: Production, Product: "fixture.premium", BasePlan: "monthly", Interval: Monthly,
	}
	sig := androidInstallationFixtureSign(t, private, proof)
	if err := verifier.VerifyProof(install, proof, sig, fresh, now); err != nil {
		t.Fatal("exact installation could not prove possession", err)
	}
	for _, modified := range []func(*PlayInstallationProof){
		func(p *PlayInstallationProof) { p.Challenge[0] ^= 1 },
		func(p *PlayInstallationProof) { p.Session[0] ^= 1 },
		func(p *PlayInstallationProof) { p.Scope[0] ^= 1 },
		func(p *PlayInstallationProof) { p.Installation[0] ^= 1 },
		func(p *PlayInstallationProof) { p.Owner = p.Family },
		func(p *PlayInstallationProof) { p.Environment = Sandbox },
		func(p *PlayInstallationProof) { p.Product = "different.offer" },
		func(p *PlayInstallationProof) { p.BasePlan = "annual" },
		func(p *PlayInstallationProof) { p.Action, p.Permit = PlayInstallationRefusal, p.Challenge },
	} {
		copied := proof
		modified(&copied)
		if err := verifier.VerifyProof(install, copied, sig, fresh, now); !errors.Is(err, ErrPurchaseBinding) {
			t.Fatalf("signature survived substitution: %v", err)
		}
	}
	modifiedConfig := play.cfg
	modifiedConfig.VersionCode++
	nextPlay, err := NewPlayIntegrityVerifier(modifiedConfig, nil)
	if err != nil {
		t.Fatal(err)
	}
	superseding := &AndroidKeyAttestationVerifier{play: nextPlay, roots: pool}
	if err := superseding.VerifyProof(install, proof, sig, fresh, now); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("an enrolled key survived replacement of the approved build", err)
	}

	refusal := proof
	refusal.Action, refusal.Permit = PlayInstallationRefusal, sha256.Sum256([]byte("fixture committed permit"))
	refusal.Challenge = sha256.Sum256([]byte("separate fixture refusal challenge"))
	if err := verifier.VerifyProof(install, refusal, androidInstallationFixtureSign(t, private, refusal), fresh, now); err != nil {
		t.Fatal("matching installation could not sign the refusal challenge", err)
	}
	wrongKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifier.VerifyProof(install, proof, androidInstallationFixtureSign(t, wrongKey, proof), fresh, now); err == nil {
		t.Fatal("different key proved original possession")
	}
	for _, serial := range []string{"1", "2", "3"} {
		blocked := *fresh
		blocked.serials = map[string]bool{serial: true}
		if err := verifier.VerifyProof(install, proof, sig, &blocked, now); !errors.Is(err, ErrPurchaseBinding) {
			t.Fatal("revocation in the verified chain was ignored", err)
		}
		if _, err := verifier.VerifyEnrollment(chain, challenge, &blocked, now); !errors.Is(err, ErrPurchaseBinding) {
			t.Fatal("revocation did not stop key enrollment", err)
		}
	}
	if err := verifier.VerifyProof(install, proof, sig, fresh, fresh.until); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatal("expired status was used for the verification", err)
	}
	if _, err := verifier.VerifyEnrollment(chain, challenge, nil, now); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatal("enrollment did not require a revocation snapshot", err)
	}
}

func androidInstallationFixtureSign(t *testing.T, key *ecdsa.PrivateKey, proof PlayInstallationProof) []byte {
	t.Helper()
	payload, err := proof.signingPayload()
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(payload[:])
	signed, err := ecdsa.SignASN1(rand.Reader, key, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestAndroidAttestationStatusUsesFixedFreshHTTPSRead(t *testing.T) {
	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	valid := `{"entries":{"12":{"status":"REVOKED","reason":"KEY_COMPROMISE"},"f":{"status":"SUSPENDED"}}}`
	for _, scenario := range []struct {
		name, cache, age, body string
		code                   int
		want                   bool
	}{
		{"fresh", "public, max-age=120", "60", valid, 200, true},
		{"stale", "max-age=120", "120", valid, 200, false},
		{"no lifetime", "public", "", valid, 200, false},
		{"duplicate lifetime", "max-age=120,max-age=86400", "", valid, 200, false},
		{"redirect", "max-age=120", "", valid, 302, false},
		{"missing inventory", "max-age=120", "", "{}", 200, false},
		{"unexpected state", "max-age=120", "", `{"entries":{"12":{"status":"OTHER"}}}`, 200, false},
		{"ambiguous serial", "max-age=120", "", `{"entries":{"012":{"status":"REVOKED"}}}`, 200, false},
		{"duplicate serial", "max-age=120", "", `{"entries":{"12":{"status":"REVOKED"},"12":{"status":"SUSPENDED"}}}`, 200, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: playTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.String() != "https://android.googleapis.com/attestation/status" ||
					req.Method != http.MethodGet || req.Header.Get("Authorization") != "" {
					t.Fatal("unexpected attestation status request")
				}
				resp := playTestReply(scenario.code, scenario.body)
				resp.Header = http.Header{"Date": {now.Add(-30 * time.Second).Format(http.TimeFormat)}, "Cache-Control": {scenario.cache}}
				if scenario.age != "" {
					resp.Header.Set("Age", scenario.age)
				}
				if scenario.code == 302 {
					resp.Header.Set("Location", "https://unapproved.example.test/status")
				}
				return resp, nil
			})}
			status, err := FetchAndroidAttestationStatus(t.Context(), client, func() time.Time { return now })
			if scenario.want {
				if err != nil || !status.until.Equal(now.Add(time.Minute)) || !status.serials["12"] || !status.serials["f"] {
					t.Fatal("unexpected official status snapshot", err)
				}
			} else if !errors.Is(err, ErrStoreUnavailable) {
				t.Fatal("unsafe status accepted", err)
			}
			if calls != 1 {
				t.Fatalf("unexpected status request count %d", calls)
			}
		})
	}
}

func androidFixtureCertificate(t *testing.T, now time.Time, serial int64, parent *x509.Certificate, signer *ecdsa.PrivateKey,
	ca bool, extensions ...pkix.Extension) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	return androidFixtureConfiguredCertificate(t, now, serial, parent, signer, ca, nil, extensions...)
}

func androidFixtureConfiguredCertificate(t *testing.T, now time.Time, serial int64, parent *x509.Certificate, signer *ecdsa.PrivateKey,
	ca bool, configure func(*x509.Certificate), extensions ...pkix.Extension) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "Disposable fixture " + big.NewInt(serial).String()},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: ca, ExtraExtensions: extensions,
	}
	if ca {
		template.KeyUsage |= x509.KeyUsageCertSign
	}
	if configure != nil {
		configure(template)
	}
	if parent == nil {
		parent, signer = template, key
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

type androidKeyDescriptionFixture struct {
	challenge, signer                     [32]byte
	app                                   string
	code                                  int64
	attestationLevel, keyLevel, bootState asn1.Enumerated
	locked, duplicate                     bool
	origin                                int
	unique                                []byte
	descriptionVersion, keyVersion        int
	signers                               [][]byte
}

func (f androidKeyDescriptionFixture) extension(t *testing.T) pkix.Extension {
	t.Helper()
	marshal := func(value any) []byte {
		raw, err := asn1.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	tag := func(id int, inner any) []byte {
		return marshal(asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: id, IsCompound: true, Bytes: marshal(inner)})
	}
	if f.descriptionVersion == 0 {
		f.descriptionVersion, f.keyVersion = 4, 41
	}
	if len(f.signers) == 0 {
		f.signers = [][]byte{f.signer[:]}
	}
	appRow := marshal(struct {
		Name []byte
		Code int64
	}{[]byte(f.app), f.code})
	signers := make([]byte, 0, len(f.signers)*34)
	for _, signer := range f.signers {
		signers = append(signers, marshal(signer)...)
	}
	app := marshal(struct{ Packages, Certificates asn1.RawValue }{
		asn1.RawValue{Tag: asn1.TagSet, IsCompound: true, Bytes: appRow},
		asn1.RawValue{Tag: asn1.TagSet, IsCompound: true, Bytes: signers},
	})
	software := asn1.RawValue{Tag: asn1.TagSequence, IsCompound: true, Bytes: tag(709, app)}
	root := append(marshal(bytes.Repeat([]byte{1}, 32)), marshal(f.locked)...)
	root = append(root, marshal(f.bootState)...)
	if f.descriptionVersion >= 3 {
		root = append(root, marshal(bytes.Repeat([]byte{2}, 32))...)
	}
	boot := asn1.RawValue{Tag: asn1.TagSequence, IsCompound: true, Bytes: root}
	list := bytes.Join([][]byte{
		tag(1, asn1.RawValue{Tag: asn1.TagSet, IsCompound: true, Bytes: marshal(2)}),
		tag(2, 3), tag(3, 256),
		tag(5, asn1.RawValue{Tag: asn1.TagSet, IsCompound: true, Bytes: marshal(4)}),
		tag(10, 1), tag(702, f.origin), tag(704, boot),
	}, nil)
	if f.duplicate {
		list = append(list, tag(702, 0)...)
	}
	der := marshal(struct {
		Version            int
		Attestation        asn1.Enumerated
		KeyVersion         int
		KeyLevel           asn1.Enumerated
		Challenge, Unique  []byte
		Software, Hardware asn1.RawValue
	}{f.descriptionVersion, f.attestationLevel, f.keyVersion, f.keyLevel, f.challenge[:], f.unique, software,
		asn1.RawValue{Tag: asn1.TagSequence, IsCompound: true, Bytes: list}})
	return pkix.Extension{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17}, Value: der}
}

func TestAndroidInstallationRetainsOnlyVerifiedLegacyFactoryExpiryException(t *testing.T) {
	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	challenge := sha256.Sum256([]byte("disposable factory enrolment"))
	signer := sha256.Sum256([]byte("disposable factory signing cert"))
	play, err := NewPlayIntegrityVerifier(PlayIntegrityConfig{
		Package: AppSandboxBundle, VersionCode: 49, Certificates: [][32]byte{signer},
		Scope:       sha256.Sum256([]byte("disposable scope")),
		AccessToken: func(context.Context) (string, error) { return "", ErrStoreUnavailable },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	factory, factoryKey := androidFixtureCertificate(t, now, 1, nil, nil, true)
	remote, remoteKey := androidFixtureCertificate(t, now, 6, nil, nil, true)
	pool := x509.NewCertPool()
	pool.AddCert(factory)
	pool.AddCert(remote)
	verifier := &AndroidKeyAttestationVerifier{play: play, roots: pool, factoryRoot: factory}
	fresh := &AndroidAttestationStatus{until: now.Add(time.Hour), observed: now, serials: map[string]bool{}}
	provisioned := pkix.Extension{Id: androidProvisioningOID, Value: []byte{0xa0}}
	f := androidKeyDescriptionFixture{challenge: challenge, app: AppSandboxBundle, code: 49, signer: signer,
		attestationLevel: 1, keyLevel: 1, locked: true}
	earlier := &x509.Certificate{SerialNumber: big.NewInt(9), Subject: factory.Subject,
		NotBefore: now.Add(-72 * time.Hour), NotAfter: now.Add(-48 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	earlierDER, err := x509.CreateCertificate(rand.Reader, earlier, earlier, &factoryKey.PublicKey, factoryKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, serial                           string
		rkp, otherRoot, expiredLeaf, olderRoot bool
		want                                   bool
	}{
		{name: "factory with the pinned root", serial: "licensed fixture", want: true},
		{name: "factory with a previous certificate for the pinned key", serial: "licensed fixture", olderRoot: true, want: true},
		{name: "unsigned factory classification"},
		{name: "RKP under RSA", serial: "licensed fixture", rkp: true},
		{name: "other root", serial: "licensed fixture", otherRoot: true},
		{name: "expired app leaf", serial: "licensed fixture", expiredLeaf: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, key := factory, factoryKey
			if tc.otherRoot {
				parent, key = remote, remoteKey
			}
			var extensions []pkix.Extension
			if tc.rkp {
				extensions = append(extensions, provisioned)
			}
			intCert, intKey := androidFixtureConfiguredCertificate(t, now, 2, parent, key, true, func(c *x509.Certificate) {
				c.Subject.SerialNumber = tc.serial
				c.NotBefore, c.NotAfter = now.Add(-48*time.Hour), now.Add(-24*time.Hour)
			}, extensions...)
			leaf, _ := androidFixtureConfiguredCertificate(t, now, 3, intCert, intKey, false, func(c *x509.Certificate) {
				if tc.expiredLeaf {
					c.NotBefore, c.NotAfter = now.Add(-48*time.Hour), now.Add(-24*time.Hour)
				}
			}, f.extension(t))
			chain := [][]byte{leaf.Raw, intCert.Raw, parent.Raw}
			if tc.olderRoot {
				chain[2] = earlierDER
			}
			got, err := verifier.VerifyEnrollment(chain, challenge, fresh, now)
			if tc.want != (err == nil) {
				t.Fatalf("factory expiry exception mismatch: %v", err)
			}
			if tc.want {
				if !got.expires.Equal(leaf.NotAfter) {
					t.Fatal("wrong installation expiry")
				}
				revoked := *fresh
				revoked.serials = map[string]bool{"2": true}
				if _, err := verifier.VerifyEnrollment(chain, challenge, &revoked, now); err == nil {
					t.Fatal("the legacy signer serial escaped revocation")
				}
				if tc.olderRoot {
					revoked.serials = map[string]bool{"9": true}
					if _, err := verifier.VerifyEnrollment(chain, challenge, &revoked, now); err == nil {
						t.Fatal("the presented root generation's serial escaped revocation")
					}
				}
			}
		})
	}
}

func TestAndroidAttestationDescriptionRequiresCanonicalApprovedSignerSet(t *testing.T) {
	challenge := sha256.Sum256([]byte("canonical fixture nonce"))
	low, high := [32]byte{1}, [32]byte{2}
	play, err := NewPlayIntegrityVerifier(PlayIntegrityConfig{Package: AppSandboxBundle, VersionCode: 49,
		Certificates: [][32]byte{low, high}, Scope: sha256.Sum256([]byte("fixture scope")),
		AccessToken: func(context.Context) (string, error) { return "", ErrStoreUnavailable }}, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := AndroidKeyAttestationVerifier{play: play}
	f := androidKeyDescriptionFixture{challenge: challenge, app: AppSandboxBundle, code: 49, signer: low,
		attestationLevel: 1, keyLevel: 1, locked: true}
	for _, tc := range []struct {
		signers [][]byte
		want    bool
	}{
		{[][]byte{low[:], high[:]}, true},
		{[][]byte{high[:], low[:]}, false},
		{[][]byte{low[:], low[:]}, false},
	} {
		f.signers = tc.signers
		if got := v.acceptsAndroidDescription(f.extension(t).Value, challenge); got != tc.want {
			t.Fatalf("unexpected signer-set result %t", got)
		}
	}
	f.signers = nil
	for _, pair := range [][2]int{{2, 3}, {3, 4}, {4, 41}, {100, 100}, {200, 200}, {300, 300}, {400, 400}, {500, 500}} {
		f.descriptionVersion, f.keyVersion = pair[0], pair[1]
		if !v.acceptsAndroidDescription(f.extension(t).Value, challenge) {
			t.Fatalf("supported schema rejected: %v", pair)
		}
	}
	for _, pair := range [][2]int{{4, 4}, {4, 100}, {500, 41}, {900, 900}} {
		f.descriptionVersion, f.keyVersion = pair[0], pair[1]
		if v.acceptsAndroidDescription(f.extension(t).Value, challenge) {
			t.Fatalf("unknown schema accepted: %v", pair)
		}
	}
}
