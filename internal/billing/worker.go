package billing

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const (
	appleBatchSize = 25
	appleMaxTries  = 5
	appleLease     = time.Minute
	appleJobBudget = 20 * time.Second
)

const appleReconciliationSchema = `
CREATE TABLE IF NOT EXISTS billing_apple_notices(
 environment TEXT NOT NULL CHECK(environment IN ('sandbox','production')),
 event_id TEXT NOT NULL, binding TEXT NOT NULL REFERENCES billing_attempts(binding) ON DELETE CASCADE,
 transaction_id TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
 due_ns INTEGER NOT NULL, lease TEXT NOT NULL DEFAULT '', lease_ns INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL DEFAULT 'ready' CHECK(state IN ('ready','done','failed')),
 PRIMARY KEY(environment,event_id)
) STRICT;
CREATE INDEX IF NOT EXISTS billing_apple_notices_due ON billing_apple_notices(environment,state,due_ns,lease_ns);
CREATE INDEX IF NOT EXISTS billing_apple_notices_binding ON billing_apple_notices(binding);
` + appleSandboxFinishSchema + applePublicFinishSchema + `
CREATE TABLE IF NOT EXISTS billing_apple_history(
 environment TEXT NOT NULL CHECK(environment IN ('sandbox','production')), app TEXT NOT NULL,
 through_ms INTEGER NOT NULL, start_ms INTEGER NOT NULL DEFAULT 0, end_ms INTEGER NOT NULL DEFAULT 0,
 page TEXT NOT NULL DEFAULT '', PRIMARY KEY(environment,app)
) STRICT;
`

const appleSandboxFinishSchema = `
CREATE TABLE IF NOT EXISTS billing_apple_sandbox_finishes(
 environment TEXT NOT NULL CHECK(environment='sandbox'), store TEXT NOT NULL CHECK(store='apple'), proof TEXT NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 5),
 due_ns INTEGER NOT NULL DEFAULT 0, confirmed_ns INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(environment,store,proof),
 FOREIGN KEY(environment,store,proof) REFERENCES billing_periods(environment,store,proof) ON DELETE CASCADE
) STRICT;
`

const applePublicFinishSchema = `
CREATE TABLE IF NOT EXISTS billing_apple_public_finishes(
 environment TEXT NOT NULL CHECK(environment='production'), store TEXT NOT NULL CHECK(store='apple'), proof TEXT NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 5),
 due_ns INTEGER NOT NULL DEFAULT 0, confirmed_ns INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(environment,store,proof),
 FOREIGN KEY(environment,store,proof) REFERENCES billing_periods(environment,store,proof) ON DELETE CASCADE
) STRICT;
`

const publicAppleAttemptSelection = `SELECT 1 FROM billing_attempts a
 JOIN billing_public_checkout_attempts p ON p.attempt=a.id
 WHERE a.store='apple' AND p.app='dev.mychef.app'`

const publicAppleAttempt = ` AND EXISTS(` + publicAppleAttemptSelection + ` AND a.binding=n.binding AND a.environment=n.environment)`

// AppleNotice contains only the routing fields from an authenticated Apple
// notification. The source must verify the Apple signature and environment
// before enqueueing. Enqueue never grants Premium, and stores no JWS or email.
type AppleNotice struct {
	Environment              Environment
	ID, Binding, Transaction string
	unconfiguredProduct      string // Signed routing hint only. Never written to the queue.
}

func (j *Journal) EnqueueAppleNotice(ctx context.Context, n AppleNotice, now time.Time) error {
	err := j.retainAppleNotice(ctx, n, now)
	if errors.Is(err, errUnownedAppleNotice) {
		return ErrPurchaseBinding
	}
	return err
}

func (j *Journal) retainAppleNotice(ctx context.Context, n AppleNotice, now time.Time) error {
	return j.retainScopedAppleNotice(ctx, n, now, false)
}

func (j *Journal) retainScopedAppleNotice(ctx context.Context, n AppleNotice, now time.Time, public bool) error {
	if !validEnvironment(n.Environment) || !accountUUID.MatchString(n.ID) || !accountUUID.MatchString(n.Binding) ||
		!appleTransactionID.MatchString(n.Transaction) || now.IsZero() || (public && n.Environment != Production) {
		return ErrPurchaseBinding
	}
	n.ID, n.Binding = strings.ToLower(n.ID), strings.ToLower(n.Binding)
	return transaction(ctx, j.db, func(tx *sql.Tx) error {
		if err := j.requireRuntime(ctx, tx); err != nil {
			return err
		}
		if public {
			owned, err := knownPublicAppleAttempt(ctx, tx, n)
			if err != nil {
				return err
			}
			if !owned {
				if n.unconfiguredProduct != "" {
					return nil
				}
				return errUnownedAppleNotice
			}
		}
		return enqueueAppleNotice(ctx, tx, n, now)
	})
}

func knownPublicAppleAttempt(ctx context.Context, tx *sql.Tx, n AppleNotice) (bool, error) {
	var owned bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(`+publicAppleAttemptSelection+`
 AND a.binding=? AND a.environment=? AND a.state IN ('launched','fulfilled')
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')
 AND (?='' OR p.product=?))`, n.Binding, n.Environment, n.unconfiguredProduct, n.unconfiguredProduct).Scan(&owned)
	if owned && n.unconfiguredProduct != "" {
		// A signed purchase matching the original protected SKU must be
		// retried after the operator restores the missing product pin.
		return false, ErrStoreUnavailable
	}
	return owned, err
}

var errUnownedAppleNotice = errors.New("notification has no eligible purchase binding")

func enqueueAppleNotice(ctx context.Context, tx *sql.Tx, n AppleNotice, now time.Time) error {
	owner := retentionFrom(ctx).owner
	_, err := tx.ExecContext(ctx, `INSERT INTO billing_apple_notices(environment,event_id,binding,transaction_id,due_ns)
 SELECT environment,?,binding,?,? FROM billing_attempts
 WHERE binding=? AND store='apple' AND environment=? AND state IN ('launched','fulfilled') AND (?='' OR incarnation=?)
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=billing_attempts.incarnation AND d.state!='cancelled')
 ON CONFLICT(environment,event_id) DO NOTHING`, n.ID, n.Transaction, timeNS(now), n.Binding, n.Environment, owner, owner)
	if err != nil {
		return err
	}
	var bound, ref string
	err = tx.QueryRowContext(ctx, `SELECT n.binding,n.transaction_id FROM billing_apple_notices n
 JOIN billing_attempts a ON a.binding=n.binding WHERE n.environment=? AND n.event_id=? AND (?='' OR a.incarnation=?)`,
		n.Environment, n.ID, owner, owner).Scan(&bound, &ref)
	if errors.Is(err, sql.ErrNoRows) {
		return errUnownedAppleNotice
	}
	if err == nil && (bound != n.Binding || ref != n.Transaction) {
		return ErrPurchaseBinding
	}
	return err
}

type appleWork struct {
	AppleNotice
	Lease    string
	Attempts int
}

func (j *Journal) claimAppleNotice(ctx context.Context, env Environment, now time.Time) (appleWork, error) {
	return j.claimAppleNoticeForWorker(ctx, env, now, false)
}

func (j *Journal) claimAppleNoticeForWorker(ctx context.Context, env Environment, now time.Time, public bool) (appleWork, error) {
	lease, err := binding()
	if err != nil {
		return appleWork{}, err
	}
	w := appleWork{AppleNotice: AppleNotice{Environment: env}, Lease: lease}
	owner := retentionFrom(ctx).owner
	publicFilter := ""
	if public {
		publicFilter = publicAppleAttempt
	}
	err = j.db.QueryRowContext(ctx, `UPDATE billing_apple_notices SET lease=?, lease_ns=?
 WHERE environment=? AND event_id=(SELECT n.event_id FROM billing_apple_notices n
 WHERE n.environment=? AND n.state='ready' AND n.due_ns<=? AND n.lease_ns<=?`+publicFilter+`
 AND (?='' OR EXISTS(SELECT 1 FROM billing_attempts a WHERE a.binding=n.binding AND a.incarnation=?))
 AND (NOT ? OR NOT EXISTS(SELECT 1 FROM billing_apple_notices leased
 WHERE leased.environment=n.environment AND leased.binding=n.binding AND leased.transaction_id=n.transaction_id
 AND leased.state='ready' AND leased.lease_ns>?))
 ORDER BY n.due_ns,n.event_id LIMIT 1)
 AND `+currentGenerationSQL+`=?
 RETURNING event_id,binding,transaction_id,attempts`, lease, timeNS(now.Add(appleLease)), env, env, timeNS(now), timeNS(now), owner, owner, public || owner != "", timeNS(now), j.generation).
		Scan(&w.ID, &w.Binding, &w.Transaction, &w.Attempts)
	return w, err
}

type appleFinishDeferred struct{ due time.Time }

func (*appleFinishDeferred) Error() string { return "Apple completion retry is not due" }

func (j *Journal) settleAppleNotice(ctx context.Context, w appleWork, now time.Time, result error) error {
	state, attempts, due := "done", w.Attempts, now
	var deferred *appleFinishDeferred
	switch {
	case result == nil:
	case errors.As(result, &deferred):
		state, due = "ready", deferred.due
	default:
		state, attempts = "ready", attempts+1
		due = now.Add(time.Minute << w.Attempts)
		if attempts >= appleMaxTries {
			state = "failed"
		}
	}
	// A crash, late reply, or deletion may remove this lease. Never change
	// another worker's lease or recreate work after the original owner is gone.
	owner := retentionFrom(ctx).owner
	_, err := j.db.ExecContext(ctx, `UPDATE billing_apple_notices SET state=?, attempts=?, due_ns=?, lease='',lease_ns=0
 WHERE environment=? AND event_id=? AND lease=? AND state='ready'
 AND (?='' OR EXISTS(SELECT 1 FROM billing_attempts a WHERE a.binding=billing_apple_notices.binding AND a.incarnation=?))`,
		state, attempts, timeNS(due), w.Environment, w.ID, w.Lease, owner, owner)
	return err
}

type ReconcileBatch struct {
	Processed int
	Failed    int // Total outstanding exhausted jobs, including jobs from earlier runs.
}

type AppleReconciler struct {
	Journal     *Journal
	Environment Environment
	Offers      []Offer
	Provider    RestoreProvider
	Now         func() time.Time
	// WithLiveOwner must confirm the original incarnation and deployment
	// generation and keep that authorization locked until the commit returns.
	WithLiveOwner     func(context.Context, string, func() error) error
	finishTransaction func(context.Context, string) error
	beginFinishOwner  func(context.Context, string) (func(), error)
}

// NewPublicAppleNoticeReconciler prepares the production notice drain. Its
// caller supplies the protected runtime and per-request provider admission.
func NewPublicAppleNoticeReconciler(ctx context.Context, j *Journal, provider *AppleProvider, offers []Offer,
	withOwner func(context.Context, string, func() error) error, beginOwner func(context.Context, string) (func(), error)) (*AppleReconciler, error) {
	if j == nil || j.generation == "" || provider == nil || withOwner == nil || beginOwner == nil || len(offers) == 0 ||
		!isPublicAppleProvider(provider.cfg) {
		return nil, ErrStoreUnavailable
	}
	for _, offer := range offers {
		if !validPublicCheckoutOffer(offer) || offer.Store != Apple || provider.cfg.Products[offer.Product] != offer.Interval {
			return nil, ErrPurchaseBinding
		}
	}
	if err := j.CurrentRuntime(ctx); err != nil {
		return nil, err
	}
	if err := checkCompletionStorage(ctx, j.db, "billing_apple_public_finishes", applePublicFinishSchema); err != nil {
		return nil, err
	}
	return &AppleReconciler{Journal: j, Environment: Production, Provider: provider,
		Offers: append([]Offer(nil), offers...), WithLiveOwner: withOwner,
		finishTransaction: provider.finishPublicTransaction, beginFinishOwner: beginOwner}, nil
}

// RunBatch is one bounded drain; the application supplies scheduling and a
// health check for outstanding failures. Errors from the provider stay here.
func (r AppleReconciler) RunBatch(ctx context.Context) (ReconcileBatch, error) {
	var batch ReconcileBatch
	if r.Journal == nil || r.Provider == nil || r.WithLiveOwner == nil || !validEnvironment(r.Environment) {
		return batch, ErrStoreUnavailable
	}
	if err := r.Journal.CurrentRuntime(ctx); err != nil {
		return batch, err
	}
	now := r.Now
	if now == nil {
		now = time.Now
	}
	scope := retentionFrom(ctx)
	nativeFence, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
	publicFinish := r.finishTransaction != nil && r.Environment == Production
	if r.finishTransaction != nil && (r.beginFinishOwner == nil || nativeFence == nil ||
		(publicFinish && scope.owner != "") || (!publicFinish && (!validOwner(scope.owner) || scope.fence == nil))) {
		return batch, ErrPurchaseBinding
	}
	for range appleBatchSize {
		w, err := claimWorkerState(ctx, scope, func() (appleWork, error) {
			return r.Journal.claimAppleNoticeForWorker(ctx, r.Environment, now(), publicFinish)
		})
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return batch, err
		}
		result := r.reconcileNotice(ctx, w, now)
		if err := scope.commit(ctx, func() error {
			return r.Journal.settleAppleNotice(ctx, w, now(), result)
		}); err != nil {
			return batch, err
		}
		batch.Processed++
	}
	countFailed := `SELECT count(*) FROM billing_apple_notices n WHERE environment=? AND state='failed'`
	if publicFinish {
		countFailed += publicAppleAttempt
	}
	err := r.Journal.db.QueryRowContext(ctx, countFailed, r.Environment).Scan(&batch.Failed)
	return batch, err
}

func (r AppleReconciler) reconcileNotice(parent context.Context, w appleWork, now func() time.Time) error {
	ctx, cancel := context.WithTimeout(parent, appleJobBudget)
	defer cancel()
	var owner string
	err := r.Journal.db.QueryRowContext(ctx, `SELECT incarnation FROM billing_attempts
 WHERE binding=? AND environment=? AND store='apple' AND state IN ('launched','fulfilled')`,
		w.Binding, w.Environment).Scan(&owner)
	if err != nil {
		return err
	}
	funded := false
	result, err := r.Journal.restoreWithHooks(r.bindPublicProofOwner(ctx, owner), owner, Apple, w.Environment, r.Offers, w.Transaction,
		noticeVerifier{r.Provider, w}, func(commit func() error) error {
			return r.WithLiveOwner(ctx, owner, commit)
		}, func(ctx context.Context, tx *sql.Tx) error {
			return appleNoticeLease(ctx, tx, w, now())
		}, func(_ context.Context, _ *sql.Tx, p VerifiedPeriod) error {
			funded = !p.Revoked
			return nil
		})
	if err != nil || r.finishTransaction == nil || !funded {
		return err
	}
	if !result.CompleteStoreTransaction || (w.Environment == Sandbox && retentionFrom(ctx).owner != owner) {
		return ErrPurchaseBinding
	}
	return r.finishAppleNotice(ctx, owner, w, now)
}

// bindPublicProofOwner authorizes each exact account-specific request at
// submission. The initial lookup and the provider response do not hold the
// deletion lock. Commit independently rechecks the owner.
func (r AppleReconciler) bindPublicProofOwner(ctx context.Context, owner string) context.Context {
	if r.Environment != Production || r.finishTransaction == nil {
		return ctx
	}
	admit, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
	return WithProviderSubmission(ctx, func(ctx context.Context) (func(), error) {
		if admit == nil || r.beginFinishOwner == nil {
			return nil, ErrPurchaseBinding
		}
		release, err := admit(ctx)
		if err != nil {
			return nil, err
		}
		releaseOwner, err := r.beginFinishOwner(ctx, owner)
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

func (r AppleReconciler) finishAppleNotice(ctx context.Context, owner string, w appleWork, now func() time.Time) error {
	nativeFence, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
	if nativeFence == nil {
		return ErrPurchaseBinding
	}
	var confirmed, due int64
	var tries int
	finishes := "billing_apple_sandbox_finishes"
	if w.Environment == Production {
		finishes = "billing_apple_public_finishes"
	}
	err := r.Journal.db.QueryRowContext(ctx, `SELECT confirmed_ns,due_ns,attempts FROM `+finishes+`
 WHERE environment=? AND store='apple' AND proof=?`, w.Environment, w.Transaction).Scan(&confirmed, &due, &tries)
	switch {
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	case confirmed > 0:
		return nil
	case tries >= appleMaxTries:
		return ErrUnresolved
	case due > timeNS(now()):
		return &appleFinishDeferred{due: time.Unix(0, due)}
	}
	var submittedAttempt int
	ctx = WithProviderSubmission(ctx, func(ctx context.Context) (func(), error) {
		releaseNative, err := nativeFence(ctx)
		if err != nil {
			return nil, err
		}
		releaseOwner, err := r.beginFinishOwner(ctx, owner)
		if err != nil {
			releaseNative()
			return nil, err
		}
		release := func() {
			releaseOwner()
			releaseNative()
		}
		if err := transaction(ctx, r.Journal.db, func(tx *sql.Tx) error {
			at := now()
			if err := appleNoticeLease(ctx, tx, w, at); err != nil {
				return err
			}
			if err := r.Journal.appleFinishEligible(ctx, tx, owner, w); err != nil {
				return err
			}
			// Reserve the transaction's retry slot before the wire send.
			// Even a process exit or lost reply leaves the schedule durable.
			err := tx.QueryRowContext(ctx, `INSERT INTO `+finishes+`(environment,store,proof,attempts,due_ns)
 VALUES(?,'apple',?,1,?) ON CONFLICT(environment,store,proof) DO UPDATE SET
 attempts=attempts+1,due_ns=? + (? << attempts) WHERE confirmed_ns=0 AND due_ns<=? AND attempts<?
 RETURNING attempts`, w.Environment, w.Transaction, timeNS(at.Add(time.Minute)), timeNS(at),
				int64(time.Minute), timeNS(at), appleMaxTries).Scan(&submittedAttempt)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUnresolved
			}
			return err
		}); err != nil {
			release()
			return nil, err
		}
		return release, nil
	})
	if err := r.finishTransaction(ctx, w.Transaction); err != nil {
		return err
	}
	return r.WithLiveOwner(ctx, owner, func() error {
		return transaction(ctx, r.Journal.db, func(tx *sql.Tx) error {
			if err := appleNoticeLease(ctx, tx, w, now()); err != nil {
				return err
			}
			if err := r.Journal.appleFinishEligible(ctx, tx, owner, w); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `UPDATE `+finishes+` SET confirmed_ns=?,due_ns=0
 WHERE environment=? AND store='apple' AND proof=? AND attempts=? AND confirmed_ns=0`,
				timeNS(now()), w.Environment, w.Transaction, submittedAttempt)
			if err != nil {
				return err
			}
			if count, err := result.RowsAffected(); err != nil || count != 1 {
				return ErrUnresolved
			}
			return nil
		})
	})
}

func appleNoticeLease(ctx context.Context, db reader, w appleWork, now time.Time) error {
	var current bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_apple_notices
 WHERE environment=? AND event_id=? AND binding=? AND lease=? AND lease_ns>? AND state='ready')`,
		w.Environment, w.ID, w.Binding, w.Lease, timeNS(now)).Scan(&current)
	if err != nil {
		return err
	}
	if !current {
		return ErrUnresolved
	}
	return nil
}

func (j *Journal) appleFinishEligible(ctx context.Context, db reader, owner string, w appleWork) error {
	var eligible bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_periods p
 JOIN billing_subscriptions s USING(environment,store,subscription)
 JOIN billing_attempts a ON a.binding=s.binding AND a.incarnation=s.incarnation
 WHERE p.environment=? AND p.store='apple' AND p.proof=? AND p.revoked=0
 AND a.incarnation=? AND a.binding=? AND a.state='fulfilled'
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')
 AND `+currentGenerationSQL+`=?)`,
		w.Environment, w.Transaction, owner, w.Binding, j.generation).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrPurchaseBinding
	}
	return nil
}

type noticeVerifier struct {
	RestoreProvider
	work appleWork
}

func (v noticeVerifier) Verify(ctx context.Context, id string) (ProviderProof, error) {
	return v.bound(v.RestoreProvider.Verify(ctx, id))
}

func (v noticeVerifier) VerifyExisting(ctx context.Context, id string) (ProviderProof, error) {
	return v.bound(v.RestoreProvider.VerifyExisting(ctx, id))
}

func (v noticeVerifier) bound(proof ProviderProof, err error) (ProviderProof, error) {
	if err == nil && (proof.Period.Binding != v.work.Binding || proof.Period.Transaction != v.work.Transaction) {
		return ProviderProof{}, ErrPurchaseBinding
	}
	return proof, err
}
