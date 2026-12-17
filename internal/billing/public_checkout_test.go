package billing

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestPublicCheckoutCutoffPreservesAuthorizedPurchase(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	journal, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	shopper := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	family := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	otherFamily := "cccccccccccccccccccccccccccccccc"
	scope := sha256.Sum256([]byte("approved synthetic release evidence"))
	otherScope := sha256.Sum256([]byte("another synthetic release"))
	apple := Offer{Store: Apple, Environment: Production, App: AppSandboxBundle, Product: "sample.monthly", Interval: Monthly}
	play := Offer{Store: Play, Environment: Production, App: AppSandboxBundle, Product: "sample", BasePlan: "annual", Interval: Annual}
	if _, err := journal.ReservePublicCheckout(ctx, shopper, family, apple, 0, scope, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("default checkout must stay closed: %v", err)
	}
	revision, err := journal.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil || revision != 1 {
		t.Fatalf("first exact activation: %d %v", revision, err)
	}
	if _, err := journal.ReservePublicCheckout(ctx, shopper, family, apple, revision, otherScope, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("different releases cannot reserve: %v", err)
	}
	if _, err := journal.ReservePublicCheckout(ctx, shopper, family, Offer{Store: Apple, Environment: Sandbox, App: AppSandboxBundle, Product: apple.Product, Interval: Monthly}, revision, scope, now); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatalf("sandbox cannot use the production decision: %v", err)
	}
	attempt, err := journal.ReservePublicCheckout(ctx, shopper, family, apple, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	if retry, err := journal.ReservePublicCheckout(ctx, shopper, family, apple, revision, scope, now); err != nil || retry != attempt {
		t.Fatalf("reservation replay changed authority: %v", err)
	}
	if _, err := journal.ReservePublicCheckout(ctx, shopper, family, play, revision, scope, now); !errors.Is(err, ErrCheckoutBusy) {
		t.Fatalf("public stores did not serialize: %v", err)
	}
	if _, err := journal.PublicCheckoutOutcome(ctx, shopper, family, attempt.ID); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatalf("unused reservation was available for reconciliation: %v", err)
	}
	if err := journal.Launch(ctx, attempt, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("legacy launch must refuse a public reservation: %v", err)
	}
	if err := journal.authorizePublicCheckout(ctx, journal.db, shopper, otherFamily, attempt, apple, revision, scope, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("other family authorized a purchase: %v", err)
	}
	wrongOffer := apple
	wrongOffer.Product = "different-product"
	if err := journal.authorizePublicCheckout(ctx, journal.db, shopper, family, attempt, wrongOffer, revision, scope, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("wrong catalog authorized a purchase: %v", err)
	}
	if err := journal.authorizePublicCheckout(ctx, journal.db, shopper, family, attempt, apple, revision, scope, now); err != nil {
		t.Fatal(err)
	}
	beforeStop, err := journal.ReservePublicCheckout(ctx, owner, family, play, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := journal.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false); err != nil || next != revision+1 {
		t.Fatalf("stop checkout: %v", err)
	}
	if err := journal.authorizePublicCheckout(ctx, journal.db, owner, family, beforeStop, play, revision, scope, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("stopped authorization survived: %v", err)
	}
	if _, err := journal.ReservePublicCheckout(ctx, owner, family, play, revision, scope, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("stopped reserve survived: %v", err)
	}
	if _, err := journal.PublicCheckoutOutcome(ctx, shopper, otherFamily, attempt.ID); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatalf("foreign family read previous authorization: %v", err)
	}
	restarted, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.PublicCheckoutOutcome(ctx, shopper, family, attempt.ID); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatalf("obsolete runtime returned checkout facts: %v", err)
	}
	outcome, err := restarted.PublicCheckoutOutcome(ctx, shopper, family, attempt.ID)
	if err != nil || outcome.Attempt != attempt || outcome.Offer != apple || outcome.Scope != scope || outcome.Revision != revision {
		t.Fatalf("stop/restart changed the original attempt binding: %v", err)
	}
	period := VerifiedPeriod{Store: Apple, Environment: Production, Binding: attempt.Binding,
		Subscription: "synthetic-post-stop-lineage", Transaction: "synthetic-post-stop-period", Interval: Monthly,
		StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now.Add(time.Second)}
	proof := ProviderProof{App: apple.App, Product: apple.Product, Region: "BEL", Period: period}
	if result, err := restarted.ReconcileCheckout(ctx, shopper, attempt, apple, "synthetic-receipt", fakeProvider{proof: proof}); err != nil || !result.CompleteStoreTransaction {
		t.Fatalf("existing authorized outcome did not reconcile: %v", err)
	}
	if active, err := restarted.Active(ctx, shopper, Production, now); err != nil || active == nil {
		t.Fatalf("matched funded purchase needs to remain active: %v", err)
	}
}

func TestPublicCheckoutRequiresFreshDecisionAfterRestart(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	journal, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	scope := sha256.Sum256([]byte("private synthetic release proof"))
	family := "dddddddddddddddddddddddddddddddd"
	offer := Offer{Store: Play, Environment: Production, App: AppSandboxBundle, Product: "sample", BasePlan: "monthly", Interval: Monthly}
	revision, err := journal.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := journal.ReservePublicCheckout(ctx, owner, family, offer, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.authorizePublicCheckout(ctx, fresh.db, owner, family, attempt, offer, revision, scope, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("restart reused authorization: %v", err)
	}
	if _, err := journal.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("stale runtime changed checkout policy: %v", err)
	}
	if _, err := fresh.ChangePublicCheckout(ctx, 0, scope, true); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("stale revision changed checkout policy: %v", err)
	}
	if _, err := fresh.ChangePublicCheckout(ctx, revision, scope, true); err != nil {
		t.Fatal(err)
	}
	if candidate, err := fresh.ReservePublicCheckout(ctx, owner, family, offer, revision+1, scope, now); err != nil || candidate.ID == attempt.ID {
		t.Fatalf("fresh decision must issue a new reservation: %v", err)
	}
}

func TestPublicCheckoutStopSerializesWithLaunch(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	journal, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	scope := sha256.Sum256([]byte("synthetic paired release"))
	family := "dddddddddddddddddddddddddddddddd"
	offer := Offer{Store: Apple, Environment: Production, App: AppSandboxBundle, Product: "sample.monthly", Interval: Monthly}
	revision, err := journal.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := journal.ReservePublicCheckout(ctx, owner, family, offer, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	launched := make(chan error, 1)
	stopped := make(chan error, 1)
	go func() {
		<-start
		launched <- journal.authorizePublicCheckout(ctx, journal.db, owner, family, attempt, offer, revision, scope, now)
	}()
	go func() {
		<-start
		_, err := journal.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false)
		stopped <- err
	}()
	close(start)
	launchErr, stopErr := <-launched, <-stopped
	if stopErr != nil {
		t.Fatal(stopErr)
	}
	_, outcomeErr := journal.PublicCheckoutOutcome(ctx, owner, family, attempt.ID)
	if launchErr == nil && outcomeErr != nil || launchErr != nil &&
		(!errors.Is(launchErr, ErrUnresolved) || !errors.Is(outcomeErr, ErrPurchaseBinding)) {
		t.Fatalf("inconsistent launch and stop outcomes: %v, %v", launchErr, outcomeErr)
	}
	if err := journal.authorizePublicCheckout(ctx, journal.db, owner, family, attempt, offer, revision, scope, now); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("stop allowed permit replay: %v", err)
	}
}

func TestPublicCheckoutDeletionRetiresOutcome(t *testing.T) {
	db, _, now := fixture(t)
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `PRAGMA foreign_keys=ON; ALTER TABLE lifecycle_deletions ADD COLUMN operation TEXT`); err != nil {
		t.Fatal(err)
	}
	journal, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	family := "dddddddddddddddddddddddddddddddd"
	scope := sha256.Sum256([]byte("synthetic release"))
	offer := Offer{Store: Play, Environment: Production, App: AppSandboxBundle, Product: "sample", BasePlan: "annual", Interval: Annual}
	revision, err := journal.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := journal.ReservePublicCheckout(ctx, owner, family, offer, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.authorizePublicCheckout(ctx, journal.db, owner, family, attempt, offer, revision, scope, now); err != nil {
		t.Fatal(err)
	}
	if err := transaction(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_deletions(incarnation,state,operation) VALUES(?, 'prepared', 'fixture')`, owner); err != nil {
			return err
		}
		return PurgeForDeletion(ctx, tx, "fixture", owner)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.PublicCheckoutOutcome(ctx, owner, family, attempt.ID); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatalf("deleted account can still retrieve its checkout: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM billing_public_checkout_attempts WHERE attempt=?`, attempt.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("private checkout facts remained after deletion: %d %v", count, err)
	}
}

func TestPublicCheckoutMigrationKeepsLegacyJournalAndDefaultsClosed(t *testing.T) {
	db, old, now := fixture(t)
	ctx := t.Context()
	legacy, err := old.Reserve(ctx, owner, Sandbox, Apple, Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Launch(ctx, legacy, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE billing_public_checkout_attempts; DROP TABLE billing_public_checkout_gate`); err != nil {
		t.Fatal(err)
	}
	if err := CheckRuntimeStorage(ctx, db); err != nil {
		t.Fatalf("old journal should still open for restore and reconciliation: %v", err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.QueryRowContext(ctx, `SELECT state FROM billing_attempts WHERE id=?`, legacy.ID).Scan(&state); err != nil || state != "launched" {
		t.Fatalf("journal preparation mutated ongoing legacy purchase: %s %v", state, err)
	}
	var active bool
	if err := db.QueryRowContext(ctx, `SELECT enabled FROM billing_public_checkout_gate WHERE singleton=1`).Scan(&active); err != nil || active {
		t.Fatalf("prepared public gate must remain closed: %t %v", active, err)
	}
}
