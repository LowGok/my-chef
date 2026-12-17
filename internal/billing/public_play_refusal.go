package billing

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"
)

const publicPlayRefusalSchema = `
CREATE TABLE IF NOT EXISTS billing_public_play_refusals(
 attempt TEXT PRIMARY KEY NOT NULL REFERENCES billing_attempts(id) ON DELETE CASCADE,
 session_digest BLOB NOT NULL CHECK(length(session_digest)=32), digest BLOB NOT NULL CHECK(length(digest)=32),
 issued_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL CHECK(expires_ns>issued_ns), generation TEXT NOT NULL
) STRICT;
`

const publicPlayRefusalTarget = ` WHERE id=? AND incarnation=? AND family=? AND environment='production' AND store='play'
 AND state='launched' AND l.permit_digest=? AND l.authority=? AND p.scope=? AND p.app=? AND ` + currentGenerationSQL + `=?
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=billing_attempts.incarnation AND d.state!='cancelled')
 AND ` + withoutBoundStoreEvidence

const publicPlayRefusalWhere = ` WHERE attempt=? AND session_digest=? AND digest=?
 AND issued_ns<=? AND expires_ns>? AND generation=? AND ` + currentGenerationSQL + `=?`

func publicPlayRefusalInputs(actor PlayInstallationSession, attempt, permit string, verifier *AndroidKeyAttestationVerifier) ([32]byte, error) {
	if verifier == nil || verifier.play == nil || !validOwner(actor.Owner) || !validOwner(actor.Family) ||
		actor.Access == ([32]byte{}) || !playInstallationUUID.MatchString(attempt) || len(permit) != 64 {
		return [32]byte{}, ErrPurchaseBinding
	}
	raw, err := hex.DecodeString(permit)
	if err != nil || hex.EncodeToString(raw) != permit || [32]byte(raw) == ([32]byte{}) {
		return [32]byte{}, ErrPurchaseBinding
	}
	return [32]byte(raw), nil
}

func (j *Journal) publicPlayRefusalProof(ctx context.Context, db reader, actor PlayInstallationSession, attempt string,
	permit, challenge [32]byte, v *PlayIntegrityVerifier, status *AndroidAttestationStatus, at time.Time) (PlayInstallationProof, AndroidInstallation, error) {
	if j.generation == "" || at.IsZero() {
		return PlayInstallationProof{}, AndroidInstallation{}, ErrPurchaseBinding
	}
	proof := PlayInstallationProof{Action: PlayInstallationRefusal, Scope: v.cfg.Scope, Challenge: challenge,
		Session: actor.Access, Permit: permit, Owner: actor.Owner, Family: actor.Family, Attempt: attempt, Environment: Production}
	var installed []byte
	digest := sha256.Sum256(permit[:])
	err := db.QueryRowContext(ctx, `SELECT binding,interval,p.product,p.base_plan,l.installation FROM billing_attempts
 JOIN billing_public_checkout_attempts p ON p.attempt=billing_attempts.id
 JOIN billing_public_play_permits l ON l.attempt=billing_attempts.id`+publicPlayRefusalTarget,
		attempt, actor.Owner, publicCheckoutFamilyPrefix+actor.Family, digest[:], v.authorityDigest[:],
		v.cfg.Scope[:], v.cfg.Package, j.generation).Scan(&proof.Binding, &proof.Interval, &proof.Product, &proof.BasePlan, &installed)
	if errors.Is(err, sql.ErrNoRows) {
		return PlayInstallationProof{}, AndroidInstallation{}, ErrUnresolved
	}
	if err != nil {
		return PlayInstallationProof{}, AndroidInstallation{}, err
	}
	key, err := j.playInstallation(ctx, db, actor.Owner, actor.Family, Production, v, at)
	if err != nil {
		return PlayInstallationProof{}, AndroidInstallation{}, err
	}
	if len(installed) != 32 || [32]byte(installed) != key.ID() {
		return PlayInstallationProof{}, AndroidInstallation{}, ErrPurchaseBinding
	}
	if err := status.check(key.serials, at); err != nil {
		return PlayInstallationProof{}, AndroidInstallation{}, err
	}
	proof.Installation = key.ID()
	return proof, key, nil
}

type PublicPlayRefusalChallenge struct {
	Challenge   string `json:"challenge"`
	ProofDigest string `json:"proofDigest"`
}

// IssuePublicPlayRefusalChallenge is called under the verified session fence.
// It can operate after checkout stops, but only on the original pending permit.
func (j *Journal) IssuePublicPlayRefusalChallenge(ctx context.Context, actor PlayInstallationSession, attempt, givenPermit string,
	verifier *AndroidKeyAttestationVerifier, status *AndroidAttestationStatus, at time.Time) (PublicPlayRefusalChallenge, error) {
	permit, err := publicPlayRefusalInputs(actor, attempt, givenPermit, verifier)
	if err != nil {
		return PublicPlayRefusalChallenge{}, err
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return PublicPlayRefusalChallenge{}, err
	}
	digest := sha256.Sum256(nonce[:])
	result := PublicPlayRefusalChallenge{Challenge: base64.RawURLEncoding.EncodeToString(nonce[:])}
	err = transaction(ctx, j.db, func(tx *sql.Tx) error {
		proof, key, err := j.publicPlayRefusalProof(ctx, tx, actor, attempt, permit, nonce, verifier.play, status, at)
		if err != nil {
			return err
		}
		payload, err := proof.signingPayload()
		if err != nil {
			return err
		}
		result.ProofDigest = base64.RawURLEncoding.EncodeToString(payload[:])
		end := at.Add(playLaunchChallengeLifetime)
		if key.expires.Before(end) {
			end = key.expires
		}
		return transition(ctx, tx, `INSERT INTO billing_public_play_refusals
 (attempt,session_digest,digest,issued_ns,expires_ns,generation) VALUES(?,?,?,?,?,?)
 ON CONFLICT(attempt) DO UPDATE SET session_digest=excluded.session_digest,digest=excluded.digest,
 issued_ns=excluded.issued_ns,expires_ns=excluded.expires_ns,generation=excluded.generation`,
			attempt, actor.Access[:], digest[:], timeNS(at), timeNS(end), j.generation)
	})
	if err != nil {
		return PublicPlayRefusalChallenge{}, err
	}
	return result, nil
}

// CompletePublicPlayRefusal consumes an exact fresh proof from the original
// installation only when no store evidence has arrived. The device must sign
// this challenge only from its durable, still-running pre-invocation refusal.
func (j *Journal) CompletePublicPlayRefusal(ctx context.Context, actor PlayInstallationSession, attempt, givenPermit string,
	nonce [32]byte, signature []byte, verifier *AndroidKeyAttestationVerifier, status *AndroidAttestationStatus,
	withLiveSession func(func() error) error, clock func() time.Time) error {
	permit, err := publicPlayRefusalInputs(actor, attempt, givenPermit, verifier)
	if err != nil || nonce == ([32]byte{}) || withLiveSession == nil {
		return ErrPurchaseBinding
	}
	if clock == nil {
		clock = time.Now
	}
	at := clock()
	digest := sha256.Sum256(nonce[:])
	args := func(t time.Time) []any {
		return []any{attempt, actor.Access[:], digest[:], timeNS(t), timeNS(t), j.generation, j.generation}
	}
	var eligible bool
	if err := j.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_public_play_refusals`+
		publicPlayRefusalWhere+`)`, args(at)...).Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return ErrUnresolved
	}
	proof, key, err := j.publicPlayRefusalProof(ctx, j.db, actor, attempt, permit, nonce, verifier.play, status, at)
	if err != nil {
		return err
	}
	if err := verifier.VerifyProof(key, proof, signature, status, at); err != nil {
		return err
	}
	var committed bool
	err = withLiveSession(func() error {
		err := transaction(ctx, j.db, func(tx *sql.Tx) error {
			at := clock()
			current, _, err := j.publicPlayRefusalProof(ctx, tx, actor, attempt, permit, nonce, verifier.play, status, at)
			if err != nil {
				return err
			}
			if current != proof {
				return ErrPurchaseBinding
			}
			if err := transition(ctx, tx, `DELETE FROM billing_public_play_refusals`+publicPlayRefusalWhere, args(at)...); err != nil {
				return err
			}
			return transition(ctx, tx, `UPDATE billing_attempts SET state='cancelled' WHERE id=? AND state='launched' AND `+
				withoutBoundStoreEvidence, attempt)
		})
		committed = err == nil
		return err
	})
	if err == nil && !committed {
		return ErrUnresolved
	}
	return err
}
