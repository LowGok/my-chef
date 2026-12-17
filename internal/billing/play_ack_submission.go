package billing

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const playSandboxAckSchema = `
CREATE TABLE IF NOT EXISTS billing_play_sandbox_ack_windows(
 token_digest TEXT PRIMARY KEY NOT NULL CHECK(length(token_digest)=64),
 binding TEXT NOT NULL REFERENCES billing_attempts(binding) ON DELETE CASCADE,
 retry_ns INTEGER NOT NULL,
 attempts INTEGER NOT NULL CHECK(attempts BETWEEN 1 AND 5)
) STRICT;
`

const playPublicAckSchema = `
CREATE TABLE IF NOT EXISTS billing_play_public_ack_windows(
 token_digest TEXT PRIMARY KEY NOT NULL CHECK(length(token_digest)=64),
 binding TEXT NOT NULL REFERENCES billing_attempts(binding) ON DELETE CASCADE,
 retry_ns INTEGER NOT NULL,
 attempts INTEGER NOT NULL CHECK(attempts BETWEEN 1 AND 5)
) STRICT;
`

const playAckRetry = time.Minute

type playAckSubmissionKey struct{}

func (r PlayReconciler) acknowledgeWithLease(ctx context.Context, owner, token, binding, predecessor string,
	now func() time.Time, lease func(context.Context, reader, time.Time) error) error {
	db := r.Inbox.journal.db
	if err := r.WithLiveOwner(ctx, owner, func() error { return lease(ctx, db, now()) }); err != nil {
		return err
	}
	if r.Inbox.appSandbox || r.Inbox.public {
		nativeFence, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
		if nativeFence == nil || r.beginAckOwner == nil {
			return ErrPurchaseBinding
		}
		digest := playTokenDigest(token)
		submit := providerSubmission(func(ctx context.Context) (func(), error) {
			releaseNative, err := nativeFence(ctx)
			if err != nil {
				return nil, err
			}
			releaseOwner, err := r.beginAckOwner(ctx, owner)
			if err != nil {
				releaseNative()
				return nil, err
			}
			release := func() {
				releaseOwner()
				releaseNative()
			}
			err = transaction(ctx, db, func(tx *sql.Tx) error {
				at := now()
				if err := lease(ctx, tx, at); err != nil {
					return err
				}
				return reservePlayAcknowledgement(ctx, tx, r.Inbox.public, owner, binding, digest, predecessor, at)
			})
			if err != nil {
				release()
				return nil, err
			}
			return release, nil
		})
		ctx = context.WithValue(r.bindPublicProofOwner(ctx, owner), playAckSubmissionKey{}, submit)
	}
	if predecessor != "" {
		if r.AcknowledgeReplacement == nil {
			return ErrStoreUnavailable
		}
		return r.AcknowledgeReplacement(ctx, token, binding, predecessor)
	}
	return r.Acknowledge(ctx, token, binding)
}

func reservePlayAcknowledgement(ctx context.Context, tx *sql.Tx, public bool, owner, binding, digest, predecessor string, at time.Time) error {
	var reserved int
	table, env, scope := "billing_play_sandbox_ack_windows", Sandbox, ""
	if public {
		table, env, scope = "billing_play_public_ack_windows", Production, publicPlayAttempt
	}
	err := tx.QueryRowContext(ctx, `INSERT INTO `+table+`(token_digest,binding,retry_ns,attempts)
 SELECT ?,a.binding,?,1 FROM billing_attempts a JOIN billing_subscriptions s USING(binding)
 WHERE a.binding=? AND a.incarnation=? AND a.environment=? AND a.store='play' AND a.state='fulfilled'`+scope+`
 AND s.environment=a.environment AND s.store=a.store AND s.incarnation=a.incarnation
 AND ((?='' AND s.subscription=?) OR EXISTS(SELECT 1 FROM billing_play_replacements r
 WHERE r.environment=s.environment AND r.binding=a.binding AND r.predecessor=? AND r.successor=?))
 AND EXISTS(SELECT 1 FROM billing_periods p WHERE p.environment=s.environment AND p.store=s.store
 AND p.subscription=s.subscription AND p.revoked=0 AND p.starts_ns<=? AND p.ends_ns>?)
 ON CONFLICT(token_digest) DO UPDATE SET retry_ns=? + (? << min(attempts,4)), attempts=min(attempts+1,5)
 WHERE binding=excluded.binding AND retry_ns<=?
 RETURNING 1`, digest, timeNS(at.Add(playAckRetry)), binding, owner, env, predecessor, digest, predecessor, digest,
		timeNS(at), timeNS(at), timeNS(at), int64(playAckRetry), timeNS(at)).Scan(&reserved)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnresolved
	}
	return err
}
