package billing

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"
	"time"
)

func exercisePublicPlayRefusal(t *testing.T, j *Journal, request PublicPlayLaunchRequest, authority playRegistryFixture,
	key, replacement *ecdsa.PrivateKey, installation [32]byte, permit string, now time.Time) {
	t.Helper()
	ctx := t.Context()
	if _, err := j.ChangePublicCheckout(ctx, request.Revision, [32]byte{}, false); err != nil {
		t.Fatal(err)
	}
	actor := PlayInstallationSession{Owner: request.Owner, Family: request.Family, Access: request.Session}
	issue := func(session PlayInstallationSession) [32]byte {
		t.Helper()
		reply, err := j.IssuePublicPlayRefusalChallenge(ctx, session, request.Attempt.ID, permit, authority.verifier, authority.status, now)
		nonce, ok := decodePlayIntegrityDigest(reply.Challenge)
		if err != nil || !ok || len(reply.ProofDigest) != 43 {
			t.Fatal("original pending permit could not request a refusal after stop", err)
		}
		return nonce
	}
	old, current := issue(actor), issue(actor)
	if old == current {
		t.Fatal("a replacement challenge reused the old nonce")
	}
	permitBytes, err := hex.DecodeString(permit)
	if err != nil || len(permitBytes) != 32 {
		t.Fatal("invalid fixture permit", err)
	}
	sign := func(session PlayInstallationSession, private *ecdsa.PrivateKey, nonce [32]byte) []byte {
		t.Helper()
		return androidInstallationFixtureSign(t, private, PlayInstallationProof{
			Action: PlayInstallationRefusal, Installation: installation, Scope: request.Scope, Session: session.Access,
			Challenge: nonce, Permit: [32]byte(permitBytes), Owner: session.Owner, Family: session.Family,
			Attempt: request.Attempt.ID, Binding: request.Attempt.Binding, Environment: request.Offer.Environment,
			Product: request.Offer.Product, BasePlan: request.Offer.BasePlan, Interval: request.Offer.Interval,
		})
	}
	clock := func() time.Time { return now }
	allow := func(commit func() error) error { return commit() }
	complete := func(session PlayInstallationSession, submitted string, private *ecdsa.PrivateKey,
		nonce [32]byte, fence func(func() error) error, at func() time.Time) error {
		return j.CompletePublicPlayRefusal(ctx, session, request.Attempt.ID, submitted, nonce, sign(session, private, nonce),
			authority.verifier, authority.status, fence, at)
	}
	rotated := actor
	rotated.Access = sha256.Sum256([]byte("new access session for this family"))
	foreign := actor
	foreign.Family = "fedcba9876543210fedcba9876543210"
	mismatch := sha256.Sum256([]byte("an unrelated permit"))
	wrongPermit := hex.EncodeToString(mismatch[:])
	for _, bad := range []struct {
		name   string
		actor  PlayInstallationSession
		permit string
		key    *ecdsa.PrivateKey
		nonce  [32]byte
	}{
		{"superseded challenge", actor, permit, key, old},
		{"replacement key", actor, permit, replacement, current},
		{"different permit", actor, wrongPermit, key, current},
		{"different family", foreign, permit, key, current},
		{"old access session", rotated, permit, key, current},
	} {
		called := false
		fence := func(func() error) error { called = true; return nil }
		if err := complete(bad.actor, bad.permit, bad.key, bad.nonce, fence, clock); err == nil || called {
			t.Errorf("%s reached the commit fence: %v", bad.name, err)
		}
	}
	if err := complete(actor, permit, key, current, func(func() error) error { return nil }, clock); !errors.Is(err, ErrUnresolved) {
		t.Fatal("an inactive session committed refusal", err)
	}
	current = issue(rotated)
	withStoreEvidence := func(commit func() error) error {
		if _, err := j.db.ExecContext(ctx, `INSERT INTO billing_subscriptions(environment,store,subscription,binding,incarnation)
 VALUES('production','play','refusal-fixture',?,?)`, request.Attempt.Binding, actor.Owner); err != nil {
			t.Fatal(err)
		}
		return commit()
	}
	if err := complete(rotated, permit, key, current, withStoreEvidence, clock); !errors.Is(err, ErrUnresolved) {
		t.Fatal("store evidence arriving during verification did not block refusal", err)
	}
	if _, err := j.IssuePublicPlayRefusalChallenge(ctx, rotated, request.Attempt.ID, permit, authority.verifier, authority.status, now); !errors.Is(err, ErrUnresolved) {
		t.Fatal("store evidence did not block new challenge issuance", err)
	}
	if _, err := j.PublicCheckoutOutcome(ctx, actor.Owner, actor.Family, request.Attempt.ID); err != nil {
		t.Fatal("the attempt stopped being recoverable despite store evidence", err)
	}
	if _, err := j.db.ExecContext(ctx, `DELETE FROM billing_subscriptions WHERE binding=?`, request.Attempt.Binding); err != nil {
		t.Fatal(err)
	}
	atCommit := now
	expire := func(commit func() error) error {
		atCommit = now.Add(playLaunchChallengeLifetime)
		return commit()
	}
	if err := complete(rotated, permit, key, current, expire, func() time.Time { return atCommit }); err == nil {
		t.Fatal("the refusal crossed its cutoff inside the commit fence")
	}
	if err := complete(rotated, permit, key, current, allow, clock); err != nil {
		t.Fatal("valid refusal did not win with no store evidence", err)
	}
	if _, err := j.PublicCheckoutOutcome(ctx, actor.Owner, actor.Family, request.Attempt.ID); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("refused attempt remains payable", err)
	}
	if err := complete(rotated, permit, key, current, allow, clock); !errors.Is(err, ErrUnresolved) {
		t.Fatal("consumed refusal was reusable", err)
	}
	var state string
	if err := j.db.QueryRowContext(ctx, `SELECT state FROM billing_attempts WHERE id=?`, request.Attempt.ID).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("refusal was not committed as a terminal attempt: %q, %v", state, err)
	}
	if _, err := j.db.ExecContext(ctx, "ALTER TABLE lifecycle_deletions ADD COLUMN operation TEXT"); err != nil {
		t.Fatal(err)
	}
	if err := transaction(ctx, j.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_deletions(operation,incarnation,state) VALUES('refusal-purge',?,'prepared')`, actor.Owner); err != nil {
			return err
		}
		return PurgeForDeletion(ctx, tx, "refusal-purge", actor.Owner)
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"billing_public_play_permits", "billing_public_play_refusals", "billing_public_checkout_attempts"} {
		var remaining int
		if err := j.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE attempt=?", request.Attempt.ID).Scan(&remaining); err != nil || remaining != 0 {
			t.Errorf("account deletion retained Play attempt data in %s: %d, %v", table, remaining, err)
		}
	}
}
