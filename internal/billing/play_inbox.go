package billing

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const playInboxSchema = `
CREATE TABLE IF NOT EXISTS billing_play_notices(
 environment TEXT NOT NULL CHECK(environment IN ('sandbox','production')),
 event_id TEXT NOT NULL,
 binding TEXT NOT NULL REFERENCES billing_attempts(binding) ON DELETE CASCADE,
 token_digest TEXT NOT NULL CHECK(length(token_digest)=64),
 ciphertext BLOB NOT NULL CHECK(length(ciphertext) BETWEEN 29 AND 2076),
 due_ns INTEGER NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
 lease TEXT NOT NULL DEFAULT '', lease_ns INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL DEFAULT 'ready' CHECK(state IN ('ready','done','failed')),
 PRIMARY KEY(environment,event_id)
) STRICT;
CREATE INDEX IF NOT EXISTS billing_play_notices_binding ON billing_play_notices(binding);
CREATE INDEX IF NOT EXISTS billing_play_notices_due ON billing_play_notices(environment,state,due_ns,lease_ns);
`

// PlayInbox records minimum authenticated routing data for deferred
// reconciliation. Validation never grants access or acknowledges a purchase.
// Its encryption key is scoped to the authorized store environment.
type PlayInbox struct {
	journal        *Journal
	env            Environment
	offers         []Offer
	provider       RestoreProvider
	seal           cipher.AEAD
	appSandbox     bool
	public         bool
	completionMode playCompletionMode
}

const publicPlayAttempt = ` AND EXISTS(SELECT 1 FROM billing_public_checkout_attempts p WHERE p.attempt=a.id AND p.app='dev.mychef.app')`

func (i *PlayInbox) publicAttempt() string {
	if i.public {
		return publicPlayAttempt
	}
	return ""
}

func NewPlayInbox(j *Journal, env Environment, offers []Offer, provider RestoreProvider, key []byte) (*PlayInbox, error) {
	if j == nil || provider == nil || !validEnvironment(env) || len(key) != 32 || len(offers) == 0 {
		return nil, ErrStoreUnavailable
	}
	hasApp, hasOther := false, false
	for _, offer := range offers {
		if offer.Store == Play && offer.Environment == env && offer.App != "" &&
			offer.Product != "" && offer.BasePlan != "" && validOffer(Play, env, offer.Interval) {
			if env == Sandbox && offer.App == AppSandboxBundle {
				hasApp = true
			} else {
				hasOther = true
			}
		}
	}
	// A sandbox inbox uses one app identity, including when both intervals exist.
	if !hasApp && !hasOther || hasApp && hasOther {
		return nil, ErrStoreUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrStoreUnavailable
	}
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, ErrStoreUnavailable
	}
	return &PlayInbox{journal: j, env: env, offers: append([]Offer(nil), offers...), provider: provider, seal: seal, appSandbox: hasApp}, nil
}

// NewPublicPlayInbox uses the independently supplied production key from
// the existing protected settings. It may retain Play references for recovery
// on the same journal across service restarts.
func NewPublicPlayInbox(ctx context.Context, j *Journal, offers []Offer, provider RestoreProvider, key [32]byte) (*PlayInbox, error) {
	if j == nil || j.generation == "" || key == ([32]byte{}) {
		return nil, ErrStoreUnavailable
	}
	defer clear(key[:])
	for _, offer := range offers {
		if offer.Store != Play || !validPublicCheckoutOffer(offer) {
			return nil, ErrPurchaseBinding
		}
	}
	if err := j.CurrentRuntime(ctx); err != nil {
		return nil, err
	}
	inbox, err := NewPlayInbox(j, Production, offers, provider, key[:])
	if err != nil {
		return nil, err
	}
	inbox.public = true
	return inbox, nil
}

func (i *PlayInbox) context(id, accountBinding, digest string) []byte {
	return []byte("mychef/play/inbox/v1\x00" + string(i.env) + "\x00" + id + "\x00" + accountBinding + "\x00" + digest)
}

func (i *PlayInbox) open(id, accountBinding, digest string, ciphertext []byte) (string, error) {
	cleartext, err := i.seal.Open(nil, nil, ciphertext, i.context(id, accountBinding, digest))
	if err != nil {
		return "", ErrPurchaseBinding
	}
	defer clear(cleartext)
	token := string(cleartext)
	if !validPlayToken(token) || playTokenDigest(token) != digest {
		return "", ErrPurchaseBinding
	}
	return token, nil
}

// Retain returns success for an identical authenticated redelivery. A new
// message must match an existing live checkout before it enters the journal.
func (i *PlayInbox) Retain(ctx context.Context, n PlayNotice, now time.Time) error {
	if !pubsubMessage.MatchString(n.ID) || !validPlayToken(n.Token) || now.IsZero() {
		return ErrPurchaseBinding
	}
	if err := i.journal.CurrentRuntime(ctx); err != nil {
		return err
	}
	if i.public {
		retained, err := i.recognizePublicRedelivery(ctx, n)
		if err != nil || retained {
			return err
		}
	}
	scope := retentionFrom(ctx)
	proof, err := requestProviderProof(ctx, n.Token, i.provider.VerifyExisting)
	var signup *playSignup
	if errors.As(err, &signup) {
		return scope.commit(ctx, func() error {
			return i.retainScopedSignup(ctx, signup, n.Token, scope.owner, nil, i.public)
		})
	}
	if errors.Is(err, ErrUnresolved) {
		fence := func(write func() error) error { return scope.commit(ctx, write) }
		return i.retainReplacement(ctx, scope.owner, n.Token, fence, func(ctx context.Context, tx *sql.Tx, r PlayReplacement) error {
			// Reconciliation now follows the durable, leased poll row.
			return i.recordNotice(ctx, tx, n, r.Binding, r.Current, now, "done")
		})
	}
	if err != nil {
		return err
	}
	period := proof.Period
	digest := playTokenDigest(n.Token)
	if period.Environment != i.env || period.Store != Play || !accountUUID.MatchString(period.Binding) ||
		period.Subscription != digest {
		return ErrPurchaseBinding
	}
	if _, err := i.journal.recoveryOffer(ctx, proof, i.offers); err != nil {
		return err
	}
	return scope.commit(ctx, func() error {
		return transaction(ctx, i.journal.db, func(tx *sql.Tx) error {
			return i.recordNotice(ctx, tx, n, period.Binding, digest, now, "ready")
		})
	})
}

// Exact redelivery of an encrypted notice, or a token that was durably retired
// at deletion, needs no additional Publisher lookup.
func (i *PlayInbox) recognizePublicRedelivery(ctx context.Context, n PlayNotice) (bool, error) {
	var binding, digest string
	var ciphertext []byte
	err := i.journal.db.QueryRowContext(ctx, `SELECT n.binding,n.token_digest,n.ciphertext
 FROM billing_play_notices n JOIN billing_attempts a USING(binding)
 WHERE n.environment=? AND n.event_id=?`+publicPlayAttempt+`
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')`,
		i.env, n.ID).Scan(&binding, &digest, &ciphertext)
	if err == nil {
		token, err := i.open(n.ID, binding, digest, ciphertext)
		if err != nil || token != n.Token {
			return false, ErrPurchaseBinding
		}
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return retiredPlayToken(ctx, i.journal.db, i.env, playTokenDigest(n.Token))
}

// A new RTDN token first needs an authenticated Publisher lookup. When the
// journal already links that token to an owner, require that owner's live
// fence on every outbound lookup, including on deliveries with a new ID.
type playDiscoveryBindingKey struct{}

func observePlayDiscoveryBinding(ctx context.Context, binding string) error {
	selected, _ := ctx.Value(playDiscoveryBindingKey{}).(*string)
	if selected == nil {
		return nil
	}
	binding = strings.ToLower(binding)
	if *selected != "" && *selected != binding {
		return ErrPurchaseBinding
	}
	*selected = binding
	return nil
}

func (r PlayReconciler) bindPublicDiscovery(ctx context.Context, token string) context.Context {
	i := r.Inbox
	digest := playTokenDigest(token)
	var verifiedBinding string
	ctx = context.WithValue(ctx, playDiscoveryBindingKey{}, &verifiedBinding)
	base, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
	return WithProviderSubmission(ctx, func(ctx context.Context) (func(), error) {
		if base == nil || r.beginAckOwner == nil {
			return nil, ErrPurchaseBinding
		}
		release, err := base(ctx)
		if err != nil {
			return nil, err
		}
		key, err := billingPrivacyKey(ctx, i.journal.db)
		if err != nil {
			release()
			return nil, err
		}
		marker := replayDigest(key, i.env, Play, "subscription", digest)
		clear(key)
		var count int
		var owner string
		var retired bool
		// Read ownership and the deletion marker in one snapshot so deletion
		// cannot move a token between these checks and make it appear new.
		err = i.journal.db.QueryRowContext(ctx, `WITH known(binding) AS (
 SELECT binding FROM billing_subscriptions WHERE environment=@env AND store='play' AND subscription=@digest
 UNION SELECT binding FROM billing_play_notices WHERE environment=@env AND token_digest=@digest
 UNION SELECT binding FROM billing_play_polls WHERE environment=@env AND token_digest=@digest
 UNION SELECT binding FROM billing_play_signups WHERE token_digest=@digest
 UNION SELECT binding FROM billing_play_replacements WHERE environment=@env AND (predecessor=@digest OR successor=@digest))
 SELECT count(DISTINCT a.incarnation),coalesce(min(a.incarnation),''),
 EXISTS(SELECT 1 FROM billing_replay_markers WHERE digest=@marker) FROM known JOIN billing_attempts a USING(binding)
 WHERE a.environment=@env AND a.store='play'`+publicPlayAttempt,
			sql.Named("env", i.env), sql.Named("digest", digest), sql.Named("marker", marker)).
			Scan(&count, &owner, &retired)
		if err != nil || retired || count > 1 {
			release()
			return nil, ErrPurchaseBinding
		}
		if verifiedBinding != "" {
			// A subscription GET has authenticated the binding. Join the
			// original public attempt before any account-specific follow-up.
			var verifiedOwner string
			err := i.journal.db.QueryRowContext(ctx, `SELECT a.incarnation FROM billing_attempts a
 WHERE a.binding=? AND a.environment=? AND a.store='play' AND a.state IN ('launched','fulfilled')`+publicPlayAttempt+`
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')`,
				verifiedBinding, i.env).Scan(&verifiedOwner)
			if err != nil || (count != 0 && verifiedOwner != owner) {
				release()
				return nil, ErrPurchaseBinding
			}
			owner = verifiedOwner
		} else if count == 0 {
			return release, nil
		}
		releaseOwner, err := r.beginAckOwner(ctx, owner)
		if err != nil {
			release()
			return nil, err
		}
		return func() {
			releaseOwner()
			release()
		}, nil
	})
}

func (i *PlayInbox) recordNotice(ctx context.Context, tx *sql.Tx, n PlayNotice, accountBinding, digest string, now time.Time, state string) error {
	owner := retentionFrom(ctx).owner
	raw := []byte(n.Token)
	ciphertext := i.seal.Seal(nil, nil, raw, i.context(n.ID, accountBinding, digest))
	clear(raw)
	scope := i.publicAttempt()
	if _, err := tx.ExecContext(ctx, `INSERT INTO billing_play_notices(environment,event_id,binding,token_digest,ciphertext,due_ns,state)
 SELECT environment,?,binding,?,?,?,? FROM billing_attempts a
 WHERE binding=? AND environment=? AND store='play' AND state IN ('launched','fulfilled') AND (?='' OR incarnation=?)`+scope+`
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')
 AND `+currentGenerationSQL+`=?
 ON CONFLICT(environment,event_id) DO NOTHING`,
		n.ID, digest, ciphertext, timeNS(now), state, accountBinding, i.env, owner, owner, i.journal.generation); err != nil {
		return err
	}
	if err := i.journal.requireRuntime(ctx, tx); err != nil {
		return err
	}
	var foundBinding, foundDigest string
	var stored []byte
	err := tx.QueryRowContext(ctx, `SELECT n.binding,n.token_digest,n.ciphertext FROM billing_play_notices n
 JOIN billing_attempts a USING(binding)
 WHERE n.environment=? AND n.event_id=? AND (?='' OR a.incarnation=?)`+scope+` AND NOT EXISTS(
  SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')`,
		i.env, n.ID, owner, owner).Scan(&foundBinding, &foundDigest, &stored)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (foundBinding != accountBinding || foundDigest != digest) {
		return ErrPurchaseBinding
	}
	if err != nil {
		return err
	}
	_, err = i.open(n.ID, foundBinding, foundDigest, stored)
	return err
}
