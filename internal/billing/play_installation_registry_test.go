package billing

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

type playRegistryFixture struct {
	verifier *AndroidKeyAttestationVerifier
	status   *AndroidAttestationStatus
	parent   *x509.Certificate
	key      *ecdsa.PrivateKey
	signer   [32]byte
}

func playRegistryAuthority(t *testing.T, now time.Time, transport *PlayIntegrityVerifier) playRegistryFixture {
	t.Helper()
	signer := sha256.Sum256([]byte("disposable enrolled Play signer"))
	if transport == nil {
		var err error
		transport, err = NewPlayIntegrityVerifier(PlayIntegrityConfig{
			Package: AppSandboxBundle, VersionCode: 49, Certificates: [][32]byte{signer},
			Scope:       sha256.Sum256([]byte("disposable release")),
			AccessToken: func(context.Context) (string, error) { return "", ErrStoreUnavailable },
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	signer = transport.cfg.Certificates[0]
	root, key := androidFixtureCertificate(t, now, 1, nil, nil, true)
	ca, caKey := androidFixtureCertificate(t, now, 2, root, key, true)
	pool := x509.NewCertPool()
	pool.AddCert(root)
	return playRegistryFixture{&AndroidKeyAttestationVerifier{play: transport, roots: pool},
		&AndroidAttestationStatus{until: now.Add(time.Hour), observed: now, serials: map[string]bool{}}, ca, caKey, signer}
}

func (f playRegistryFixture) chain(t *testing.T, nonce [32]byte, now time.Time) ([][]byte, *ecdsa.PrivateKey) {
	t.Helper()
	description := androidKeyDescriptionFixture{challenge: nonce, app: AppSandboxBundle, code: f.verifier.play.cfg.VersionCode,
		signer: f.signer, attestationLevel: 1, keyLevel: 1, locked: true}
	leaf, key := androidFixtureCertificate(t, now, 3, f.parent, f.key, false, description.extension(t))
	return [][]byte{leaf.Raw, f.parent.Raw}, key
}

func enrollPlayRegistryFixture(t *testing.T, j *Journal, f playRegistryFixture, actor PlayInstallationSession, now time.Time) ([32]byte, *ecdsa.PrivateKey) {
	t.Helper()
	r := PlayInstallationRegistry{Journal: j, Verifier: f.verifier, Revision: 1}
	nonce, err := r.BeginEnrollment(t.Context(), actor, f.status, now)
	if err != nil {
		t.Fatal(err)
	}
	chain, key := f.chain(t, nonce, now)
	id, err := r.Enroll(t.Context(), actor, nonce, chain, f.status, liveNativeTestSession, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return id, key
}

func TestPlayInstallationEnrollmentConsumesOnlyTheCurrentSessionChallenge(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	j, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	f := playRegistryAuthority(t, now, nil)
	if _, err := j.ChangePublicCheckout(ctx, 0, f.verifier.play.cfg.Scope, true); err != nil {
		t.Fatal(err)
	}
	actor := PlayInstallationSession{Owner: owner, Family: "0123456789abcdef0123456789abcdef",
		Access: sha256.Sum256([]byte("disposable authenticated access"))}
	swapped := actor
	swapped.Access[0] ^= 1
	reg := PlayInstallationRegistry{Journal: j, Verifier: f.verifier, Revision: 1}
	start := func(actor PlayInstallationSession) [32]byte {
		t.Helper()
		nonce, err := reg.BeginEnrollment(ctx, actor, f.status, now)
		if err != nil || nonce == ([32]byte{}) {
			t.Fatal("could not begin scoped enrollment", err)
		}
		return nonce
	}
	initial, current := start(actor), start(actor)
	chain, _ := f.chain(t, current, now)
	clock := func() time.Time { return now }
	noSession := func(func() error) error { return nil }
	fail := func(actor PlayInstallationSession, nonce [32]byte, fence func(func() error) error, timeNow func() time.Time) {
		t.Helper()
		if _, err := reg.Enroll(ctx, actor, nonce, chain, f.status, fence, timeNow); err == nil {
			t.Fatal("unapproved enrollment succeeded")
		}
	}
	fail(actor, initial, liveNativeTestSession, clock)
	fail(swapped, current, liveNativeTestSession, clock)
	fail(actor, current, noSession, clock)
	fail(actor, current, func(apply func() error) error {
		now = now.Add(playEnrollmentLifetime)
		defer func() { now = now.Add(-playEnrollmentLifetime) }()
		return apply()
	}, clock)
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER refused_key BEFORE INSERT ON billing_play_installation_keys
	 BEGIN SELECT RAISE(FAIL,'fixture key write fails'); END`); err != nil {
		t.Fatal(err)
	}
	fail(actor, current, liveNativeTestSession, clock)
	if _, err := db.ExecContext(ctx, "DROP TRIGGER refused_key"); err != nil {
		t.Fatal(err)
	}
	id, err := reg.Enroll(ctx, actor, current, chain, f.status, liveNativeTestSession, clock)
	if err != nil || id == ([32]byte{}) {
		t.Fatal("verified key could not consume the same rolled-back challenge", err)
	}
	fail(actor, current, liveNativeTestSession, clock)
	if _, err := reg.BeginEnrollment(ctx, actor, f.status, now); err == nil {
		t.Fatal("existing family key could be replaced")
	}
	refreshed, err := j.playInstallation(ctx, db, swapped.Owner, swapped.Family, Production, f.verifier.play, now)
	if err != nil || refreshed.ID() != id {
		t.Fatal("rotated access token did not retain the family's original key", err)
	}
	other := actor
	other.Owner = strings.Repeat("b", 32)
	if _, err := j.playInstallation(ctx, db, other.Owner, other.Family, Production, f.verifier.play, now); err == nil {
		t.Fatal("an enrolled key crossed its account boundary")
	}
	if _, err := j.playInstallation(ctx, db, actor.Owner, actor.Family, Sandbox, f.verifier.play, now); err == nil {
		t.Fatal("production key crossed its environment boundary")
	}

	fresh, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.playInstallation(ctx, db, actor.Owner, actor.Family, Production, f.verifier.play, now); err == nil {
		t.Fatal("obsolete journal authority retained the key")
	}
	reg.Journal = fresh
	reg.Revision, err = fresh.ChangePublicCheckout(ctx, reg.Revision, f.verifier.play.cfg.Scope, true)
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := fresh.playInstallation(ctx, db, actor.Owner, actor.Family, Production, f.verifier.play, now); err != nil || stored.ID() != id {
		t.Fatal("current journal could not reload original authority", err)
	}
	other = actor
	other.Family = strings.Repeat("c", 32)
	pending := start(other)
	pendingChain, _ := f.chain(t, pending, now)
	if _, err := db.ExecContext(ctx, "ALTER TABLE lifecycle_deletions ADD COLUMN operation TEXT"); err != nil {
		t.Fatal(err)
	}
	if err := transaction(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_deletions(operation,incarnation,state) VALUES(?,?,'prepared')`,
			"fixture", owner); err != nil {
			return err
		}
		return PurgeForDeletion(ctx, tx, "fixture", owner)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Enroll(ctx, other, pending, pendingChain, f.status, liveNativeTestSession, clock); err == nil {
		t.Fatal("a deleted account enrolled a key")
	}
	for _, query := range []string{"SELECT count(*) FROM billing_play_installation_enrollments",
		"SELECT count(*) FROM billing_play_installation_keys"} {
		var count int
		if err := db.QueryRowContext(ctx, query).Scan(&count); err != nil || count != 0 {
			t.Fatalf("deletion retained device authority: %d %v", count, err)
		}
	}
}

func TestPlayInstallationEnrollmentCannotCommitAfterStoreGenerationChanges(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	j, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	f := playRegistryAuthority(t, now, nil)
	if _, err := j.ChangePublicCheckout(ctx, 0, f.verifier.play.cfg.Scope, true); err != nil {
		t.Fatal(err)
	}
	reg := PlayInstallationRegistry{Journal: j, Verifier: f.verifier, Revision: 1}
	actor := PlayInstallationSession{Owner: owner, Family: "0123456789abcdef0123456789abcdef",
		Access: sha256.Sum256([]byte("disposable authenticated access"))}
	nonce, err := reg.BeginEnrollment(ctx, actor, f.status, now)
	if err != nil {
		t.Fatal(err)
	}
	chain, _ := f.chain(t, nonce, now)
	_, err = reg.Enroll(ctx, actor, nonce, chain, f.status, func(apply func() error) error {
		if _, err := StartRuntime(ctx, db); err != nil {
			return err
		}
		return apply()
	}, func() time.Time { return now })
	if !errors.Is(err, ErrUnresolved) {
		t.Fatal("obsolete enrollment was not fenced", err)
	}
}

func TestPlayInstallationEnrollmentHonorsStopAndConfirmsOriginalKey(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	journal, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	fixture := playRegistryAuthority(t, now, nil)
	scope := fixture.verifier.play.cfg.Scope
	actor := PlayInstallationSession{Owner: owner, Family: "0123456789abcdef0123456789abcdef", Access: sha256.Sum256([]byte("fixture access"))}
	registry := PlayInstallationRegistry{Journal: journal, Verifier: fixture.verifier, Revision: 1}
	clock := func() time.Time { return now }
	if _, err := registry.BeginEnrollment(ctx, actor, fixture.status, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("disabled checkout accepted enrollment: %v", err)
	}
	if _, _, err := registry.EnrollmentContext(ctx, actor, fixture.status, now); !errors.Is(err, ErrUnresolved) {
		t.Fatal("disabled checkout exposed an enrollment slot", err)
	}
	if _, err := journal.ChangePublicCheckout(ctx, 0, scope, true); err != nil {
		t.Fatal(err)
	}
	slot, registered, err := registry.EnrollmentContext(ctx, actor, fixture.status, now)
	if err != nil || registered || slot == ([32]byte{}) {
		t.Fatal("initial key slot was unavailable", err)
	}
	nonce, err := registry.BeginEnrollment(ctx, actor, fixture.status, now)
	if err != nil {
		t.Fatal(err)
	}
	chain, _ := fixture.chain(t, nonce, now)
	stopDuringCommit := func(commit func() error) error {
		if _, err := journal.ChangePublicCheckout(ctx, 1, [32]byte{}, false); err != nil {
			return err
		}
		return commit()
	}
	if _, err := registry.Enroll(ctx, actor, nonce, chain, fixture.status, stopDuringCommit, clock); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("enrollment committed across stop: %v", err)
	}
	if _, err := journal.ChangePublicCheckout(ctx, 2, scope, true); err != nil {
		t.Fatal(err)
	}
	registry.Revision = 3
	if _, err := registry.Enroll(ctx, actor, nonce, chain, fixture.status, liveNativeTestSession, clock); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("old challenge became eligible when checkout reopened: %v", err)
	}
	nonce, err = registry.BeginEnrollment(ctx, actor, fixture.status, now)
	if err != nil {
		t.Fatal(err)
	}
	chain, _ = fixture.chain(t, nonce, now)
	keyID, err := registry.Enroll(ctx, actor, nonce, chain, fixture.status, liveNativeTestSession, clock)
	if err != nil {
		t.Fatal(err)
	}
	rotated := actor
	rotated.Access[0] ^= 1
	if retained, registered, err := registry.EnrollmentContext(ctx, rotated, fixture.status, now); err != nil || !registered || retained != slot {
		t.Fatal("token refresh, stop and reopen changed the family's installed slot", err)
	}
	if err := registry.ConfirmEnrollment(ctx, rotated, keyID, fixture.status, now); err != nil {
		t.Fatal("original key could not be confirmed after a lost response and token refresh", err)
	}
	foreign := rotated
	foreign.Family = "fedcba9876543210fedcba9876543210"
	if unrelated, registered, err := registry.EnrollmentContext(ctx, foreign, fixture.status, now); err != nil || registered || unrelated == slot || unrelated == ([32]byte{}) {
		t.Fatal("another family reused a registered key slot", err)
	}
	if err := registry.ConfirmEnrollment(ctx, foreign, keyID, fixture.status, now); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("different family confirmed enrollment", err)
	}
	wrong := keyID
	wrong[0] ^= 1
	if err := registry.ConfirmEnrollment(ctx, rotated, wrong, fixture.status, now); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("different key confirmed enrollment", err)
	}
	if err := registry.ConfirmEnrollment(ctx, rotated, keyID, fixture.status, now.Add(time.Hour)); err == nil {
		t.Fatal("stale status confirmed enrollment")
	}
}
