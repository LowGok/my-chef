package billing

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"
)

const (
	publicAppleRefusalLifetime = applePublicChallengeLifetime
	publicAppleRefusalPurpose  = "mychef.public.storekit.refusal.v1"
)

type PublicAppleRefusalChallenge struct {
	Challenge string `json:"challenge"`
}

// Only the holder of the current runtime's original access credential can
// present this permit for refusal. The durable purchase survives a restart.
func (a *PublicAppleCheckout) permitDigest(actor PublicAppleActor, permit [sha256.Size]byte) [sha256.Size]byte {
	authority := []byte("mychef/public-apple-permit/v1\x00" + a.registry.Journal.generation + "\x00")
	authority = append(authority, actor.Access[:]...)
	return sha256.Sum256(append(authority, permit[:]...))
}

func publicAppleRefusalNonce(permit, challenge [sha256.Size]byte) [sha256.Size]byte {
	var material [2 * sha256.Size]byte
	copy(material[:sha256.Size], permit[:])
	copy(material[sha256.Size:], challenge[:])
	return sha256.Sum256(material[:])
}

func (a *PublicAppleCheckout) readRefusalClaim(ctx context.Context, db reader, actor PublicAppleActor,
	attempt string, permit, challenge [sha256.Size]byte, at time.Time) (NativeCancellation, time.Time, error) {
	if !actor.valid() || !accountUUID.MatchString(attempt) || at.IsZero() ||
		permit == ([sha256.Size]byte{}) || challenge == ([sha256.Size]byte{}) {
		return NativeCancellation{}, time.Time{}, ErrPurchaseBinding
	}
	authority, err := a.registry.scope(actor.Owner, actor.Family)
	if err != nil {
		return NativeCancellation{}, time.Time{}, err
	}
	j := a.registry.Journal
	c := NativeCancellation{Attempt: Attempt{ID: attempt, Store: Apple, Environment: Production},
		Owner: actor.Owner, Family: actor.Family, Challenge: publicAppleRefusalNonce(permit, challenge)}
	var installation []byte
	var issued int64
	digest := a.permitDigest(actor, permit)
	err = db.QueryRowContext(ctx, `SELECT binding,interval,l.installation,l.issued_ns FROM billing_attempts
 JOIN billing_public_checkout_attempts p ON p.attempt=billing_attempts.id
 JOIN billing_public_apple_permits l ON l.attempt=billing_attempts.id
 WHERE id=? AND incarnation=? AND family=? AND environment='production' AND store='apple' AND state='launched'
 AND l.permit_digest=? AND l.authority=? AND l.issued_ns<=? AND l.issued_ns>?
 AND p.app=? AND p.revision=? AND p.scope=? AND p.base_plan='' AND `+currentGenerationSQL+`=?
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=billing_attempts.incarnation AND d.state!='cancelled')
 AND `+withoutBoundStoreEvidence,
		attempt, actor.Owner, publicCheckoutFamilyPrefix+actor.Family, digest[:], authority[:],
		timeNS(at.Add(-time.Duration(applePublicPermitMillis)*time.Millisecond)),
		timeNS(at.Add(-publicAppleRefusalLifetime)), AppSandboxBundle, a.revision, a.scope[:], j.generation).
		Scan(&c.Attempt.Binding, &c.Attempt.Interval, &installation, &issued)
	if errors.Is(err, sql.ErrNoRows) {
		return NativeCancellation{}, time.Time{}, ErrUnresolved
	}
	if err != nil {
		return NativeCancellation{}, time.Time{}, err
	}
	key, err := a.registry.enrolledInstance(ctx, db, actor.Owner, actor.Family)
	if err != nil {
		return NativeCancellation{}, time.Time{}, err
	}
	if len(installation) != sha256.Size || [sha256.Size]byte(installation) != key {
		return NativeCancellation{}, time.Time{}, ErrPurchaseBinding
	}
	c.AppInstance = key
	return c, time.Unix(0, issued).Add(publicAppleRefusalLifetime), nil
}

// IssueRefusalChallenge can run after checkout stops. It can only address a
// recently authorized, still unsettled permit from the original native session.
func (a *PublicAppleCheckout) IssueRefusalChallenge(ctx context.Context, actor PublicAppleActor, attempt string,
	permit [sha256.Size]byte, now time.Time) (PublicAppleRefusalChallenge, error) {
	var nonce [sha256.Size]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return PublicAppleRefusalChallenge{}, err
	}
	j := a.registry.Journal
	err := transaction(ctx, j.db, func(tx *sql.Tx) error {
		claim, expires, err := a.readRefusalClaim(ctx, tx, actor, attempt, permit, nonce, now)
		if err != nil {
			return err
		}
		digest := nativeCancellationDigest(claim)
		return transition(ctx, tx, `INSERT INTO billing_cancel_challenges(attempt,digest,issued_ns,expires_ns,generation)
 VALUES(?,?,?,?,?) ON CONFLICT(attempt) DO UPDATE SET digest=excluded.digest,issued_ns=excluded.issued_ns,
 expires_ns=excluded.expires_ns,generation=excluded.generation`,
			attempt, digest[:], timeNS(now), timeNS(expires), j.generation)
	})
	if err != nil {
		return PublicAppleRefusalChallenge{}, err
	}
	return PublicAppleRefusalChallenge{Challenge: base64.RawURLEncoding.EncodeToString(nonce[:])}, nil
}

// CompleteRefusal verifies a pre-invocation refusal from the original live
// process. Store evidence arriving before commit takes precedence.
func (a *PublicAppleCheckout) CompleteRefusal(ctx context.Context, actor PublicAppleActor, attempt string,
	permit, nonce [sha256.Size]byte, proof []byte, withLiveSession func(func() error) error, clock func() time.Time) error {
	if withLiveSession == nil {
		return ErrPurchaseBinding
	}
	if clock == nil {
		clock = time.Now
	}
	j := a.registry.Journal
	at := clock()
	claim, _, err := a.readRefusalClaim(ctx, j.db, actor, attempt, permit, nonce, at)
	if err != nil {
		return err
	}
	digest := nativeCancellationDigest(claim)
	args := func(t time.Time) []any {
		return []any{attempt, claim.Attempt.Binding, Production, Apple, claim.Attempt.Interval, actor.Owner,
			publicCheckoutFamilyPrefix + actor.Family, j.generation, j.generation, digest[:], timeNS(t), timeNS(t)}
	}
	var eligible bool
	if err := j.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_attempts`+
		nativeCancellationEligible+`)`, args(at)...).Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return ErrUnresolved
	}
	verifier := AppleCancellationVerifier{AppID: a.registry.Verifier.AppID, Build: a.registry.Verifier.Build, Keys: a.registry}
	if err := verifier.verifyAssertion(ctx, claim, proof, publicAppleRefusalPurpose); err != nil {
		return err
	}
	committed := false
	err = withLiveSession(func() error {
		err := transaction(ctx, j.db, func(tx *sql.Tx) error {
			at := clock()
			current, _, err := a.readRefusalClaim(ctx, tx, actor, attempt, permit, nonce, at)
			if err != nil {
				return err
			}
			if current != claim {
				return ErrUnresolved
			}
			if err := transition(ctx, tx, `UPDATE billing_attempts SET state='cancelled'`+nativeCancellationEligible, args(at)...); err != nil {
				return err
			}
			return transition(ctx, tx, `DELETE FROM billing_cancel_challenges WHERE attempt=?`, attempt)
		})
		committed = err == nil
		return err
	})
	if err == nil && !committed {
		return ErrUnresolved
	}
	return err
}
