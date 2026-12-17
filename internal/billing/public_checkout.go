package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const publicCheckoutFamilyPrefix = "public/"

const publicCheckoutSchema = `
CREATE TABLE IF NOT EXISTS billing_public_checkout_gate(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), revision INTEGER NOT NULL CHECK(revision>=0),
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)), scope BLOB NOT NULL CHECK(length(scope)=32), generation TEXT NOT NULL
) STRICT;
INSERT INTO billing_public_checkout_gate(singleton,revision,enabled,scope,generation)
 VALUES(1,0,0,zeroblob(32),'') ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS billing_public_checkout_attempts(
 attempt TEXT PRIMARY KEY NOT NULL REFERENCES billing_attempts(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL CHECK(revision>0), scope BLOB NOT NULL CHECK(length(scope)=32),
 app TEXT NOT NULL, product TEXT NOT NULL, base_plan TEXT NOT NULL
) STRICT;
`

// ChangePublicCheckout records the operator's production authorization decision.
// A nonzero scope is the digest of the separately verified paired release and
// catalog evidence. No request path or runtime startup enables this gate.
func (j *Journal) ChangePublicCheckout(ctx context.Context, expected int64, scope [sha256.Size]byte, enabled bool) (int64, error) {
	if j.generation == "" || expected < 0 || enabled == (scope == [sha256.Size]byte{}) {
		return 0, ErrPurchaseBinding
	}
	var revision int64
	err := transaction(ctx, j.db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `UPDATE billing_public_checkout_gate
 SET revision=revision+1, enabled=?, scope=?, generation=?
 WHERE singleton=1 AND revision=? AND revision<9223372036854775807 AND `+currentGenerationSQL+`=?
 RETURNING revision`, enabled, scope[:], j.generation, expected, j.generation).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnresolved
		}
		if err != nil {
			return err
		}
		// A changed decision permanently invalidates unused reservations. An
		// authorized attempt stays outstanding even if no device replies.
		_, err = tx.ExecContext(ctx, `UPDATE billing_attempts SET state='cancelled'
 WHERE state='reserved' AND id IN (SELECT attempt FROM billing_public_checkout_attempts)`)
		return err
	})
	if err != nil {
		return 0, err
	}
	return revision, nil
}

const approvedPublicCheckoutGate = `EXISTS(SELECT 1 FROM billing_public_checkout_gate
 WHERE singleton=1 AND enabled=1 AND revision=? AND scope=? AND generation=?)`

func validPublicCheckoutOffer(offer Offer) bool {
	return offer.Environment == Production && validOffer(offer.Store, offer.Environment, offer.Interval) &&
		offer.App == AppSandboxBundle && strings.TrimSpace(offer.Product) != "" && len(offer.Product) <= 256 &&
		len(offer.BasePlan) <= 256 && ((offer.Store == Apple && offer.BasePlan == "") ||
		offer.Store == Play && strings.TrimSpace(offer.BasePlan) != "")
}

// ReservePublicCheckout uses the same account-wide reservation transaction as
// other billing. It attaches the trusted server-selected offer to the attempt
// only when the exact public checkout decision is current.
func (j *Journal) ReservePublicCheckout(ctx context.Context, owner, family string, offer Offer, revision int64, scope [sha256.Size]byte, now time.Time) (Attempt, error) {
	return j.reservePublicCheckout(ctx, owner, family, offer, revision, scope, now, nil)
}

func (j *Journal) reservePublicCheckout(ctx context.Context, owner, family string, offer Offer, revision int64, scope [sha256.Size]byte,
	now time.Time, afterBind func(*sql.Tx, Attempt) error) (Attempt, error) {
	if j.generation == "" || !validOwner(family) || !validPublicCheckoutOffer(offer) {
		return Attempt{}, ErrPurchaseBinding
	}
	return j.reserve(ctx, owner, publicCheckoutFamilyPrefix+family, Production, offer.Store, offer.Interval, now,
		func(ctx context.Context, tx *sql.Tx) error {
			var allowed bool
			if err := tx.QueryRowContext(ctx, `SELECT `+approvedPublicCheckoutGate, revision, scope[:], j.generation).Scan(&allowed); err != nil {
				return err
			}
			if !allowed {
				return ErrUnresolved
			}
			return nil
		}, func(ctx context.Context, tx *sql.Tx, a Attempt) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO billing_public_checkout_attempts(attempt,revision,scope,app,product,base_plan)
 VALUES(?,?,?,?,?,?) ON CONFLICT(attempt) DO NOTHING`, a.ID, revision, scope[:], offer.App, offer.Product, offer.BasePlan); err != nil {
				return err
			}
			var same bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_public_checkout_attempts
 WHERE attempt=? AND revision=? AND scope=? AND app=? AND product=? AND base_plan=?)`,
				a.ID, revision, scope[:], offer.App, offer.Product, offer.BasePlan).Scan(&same); err != nil {
				return err
			}
			if !same {
				return ErrUnresolved
			}
			if afterBind != nil {
				return afterBind(tx, a)
			}
			return nil
		})
}

func (j *Journal) publicCheckoutArgs(owner, family string, a Attempt, offer Offer, revision int64, scope [sha256.Size]byte, now time.Time) ([]any, error) {
	if j.generation == "" || !validOwner(owner) || !validOwner(family) || !validPublicCheckoutOffer(offer) ||
		a.Environment != Production || a.Store != offer.Store || a.Interval != offer.Interval || now.IsZero() {
		return nil, ErrPurchaseBinding
	}
	return []any{a.ID, a.Binding, Production, a.Store, a.Interval, owner, publicCheckoutFamilyPrefix + family,
		timeNS(now), j.generation, revision, scope[:], j.generation, revision, scope[:], offer.App, offer.Product, offer.BasePlan}, nil
}

const publicCheckoutLaunchEligible = `
 WHERE id=? AND binding=? AND environment=? AND store=? AND interval=? AND incarnation=? AND family=?
 AND state='reserved' AND expires_ns>? AND ` + currentGenerationSQL + `=? AND ` + approvedPublicCheckoutGate + `
 AND EXISTS(SELECT 1 FROM billing_public_checkout_attempts p WHERE p.attempt=billing_attempts.id
 AND p.revision=? AND p.scope=? AND p.app=? AND p.product=? AND p.base_plan=?)
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=billing_attempts.incarnation AND d.state!='cancelled')`

// authorizePublicCheckout is internal storage. Production callers must first
// verify the live session and store-specific build proof.
func (j *Journal) authorizePublicCheckout(ctx context.Context, db journalExecutor, owner, family string, a Attempt, offer Offer,
	revision int64, scope [sha256.Size]byte, now time.Time) error {
	args, err := j.publicCheckoutArgs(owner, family, a, offer, revision, scope, now)
	if err != nil {
		return err
	}
	return transition(ctx, db, `UPDATE billing_attempts SET state='launched'`+publicCheckoutLaunchEligible, args...)
}

// PublicCheckoutOutcome keeps fulfillment bound to the approved facts of an
// already authorized attempt even when checkout is now disabled or its scope
// changed. It cannot grant an entitlement or authorize another launch.
type PublicCheckoutOutcome struct {
	Attempt  Attempt
	Offer    Offer
	Scope    [sha256.Size]byte
	Revision int64
}

func (j *Journal) PublicCheckoutOutcome(ctx context.Context, owner, family, id string) (PublicCheckoutOutcome, error) {
	if j.generation == "" || !validOwner(owner) || !validOwner(family) {
		return PublicCheckoutOutcome{}, ErrPurchaseBinding
	}
	a := Attempt{ID: id, Environment: Production}
	outcome := PublicCheckoutOutcome{Offer: Offer{Environment: Production}}
	var scope []byte
	err := j.db.QueryRowContext(ctx, `SELECT a.binding,a.store,a.interval,p.app,p.product,p.base_plan,p.scope,p.revision
 FROM billing_attempts a JOIN billing_public_checkout_attempts p ON p.attempt=a.id
 WHERE a.id=? AND a.incarnation=? AND a.family=? AND a.environment='production' AND a.state IN ('launched','fulfilled')
 AND `+currentGenerationSQL+`=?
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')`,
		id, owner, publicCheckoutFamilyPrefix+family, j.generation).Scan(&a.Binding, &a.Store, &a.Interval,
		&outcome.Offer.App, &outcome.Offer.Product, &outcome.Offer.BasePlan, &scope, &outcome.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return PublicCheckoutOutcome{}, ErrPurchaseBinding
	}
	if err != nil {
		return PublicCheckoutOutcome{}, err
	}
	outcome.Attempt, outcome.Offer.Store, outcome.Offer.Interval = a, a.Store, a.Interval
	copy(outcome.Scope[:], scope)
	return outcome, nil
}

// authorizedPublicOffer returns an empty offer only for a legacy attempt. A
// public attempt must retain its originally authorized product and base plan.
func authorizedPublicOffer(ctx context.Context, db reader, attempt Attempt, family string) (Offer, error) {
	if !strings.HasPrefix(family, publicCheckoutFamilyPrefix) {
		return Offer{}, nil
	}
	offer := Offer{Store: attempt.Store, Environment: attempt.Environment, Interval: attempt.Interval}
	err := db.QueryRowContext(ctx, `SELECT app,product,base_plan FROM billing_public_checkout_attempts WHERE attempt=?`,
		attempt.ID).Scan(&offer.App, &offer.Product, &offer.BasePlan)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !validPublicCheckoutOffer(offer) {
		return Offer{}, ErrPurchaseBinding
	}
	if err != nil {
		return Offer{}, err
	}
	return offer, nil
}

// checkPublicOfferAvailability reads the same account-wide production journal
// for both stores. It does not reserve an attempt or grant an entitlement.
func (j *Journal) checkPublicOfferAvailability(ctx context.Context, owner string, revision int64, scope [sha256.Size]byte, now time.Time) error {
	if !validOwner(owner) || now.IsZero() {
		return ErrPurchaseBinding
	}
	tx, err := j.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var open bool
	if err := tx.QueryRowContext(ctx, `SELECT `+approvedPublicCheckoutGate+
		` AND `+currentGenerationSQL+`=?`, revision, scope[:], j.generation, j.generation).Scan(&open); err != nil {
		return err
	}
	if !open {
		return ErrUnresolved
	}
	subscriber, err := j.readOverview(ctx, tx, owner, "", Production, "", now)
	if err != nil {
		return err
	}
	if subscriber.Pending || subscriber.Subscription != nil {
		return ErrUnresolved
	}
	return tx.Commit()
}
