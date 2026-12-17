package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/billing"
)

func TestPremiumWorkerAdmissionProtectsTheOriginalAccount(t *testing.T) {
	app, journal, actor := accountDeletionFixture(t)
	ctx := t.Context()
	var owner string
	if err := app.SQL.QueryRowContext(ctx, "SELECT incarnation FROM account_incarnations WHERE user_id=?", actor.UserID).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err := app.SQL.ExecContext(ctx, "UPDATE users SET email_verified_at=? WHERE user_id=?", time.Now().Unix(), actor.UserID); err != nil {
		t.Fatal(err)
	}
	release, err := journal.BeginPremiumAccount(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if app.AccountWork.TryLock() {
		app.AccountWork.Unlock()
		release()
		t.Fatal("deletion or restore could take the exclusive lock during completion")
	}
	release()
	if !app.AccountWork.TryLock() {
		t.Fatal("completion did not release the account lock")
	}
	app.AccountWork.Unlock()
	if err := journal.PrepareDeletion(ctx, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", owner); err != nil {
		t.Fatal(err)
	}
	if release, err := journal.BeginPremiumAccount(ctx, owner); err == nil {
		release()
		t.Fatal("prepared deletion still allowed a store completion")
	}
}

func TestPremiumRestoreRetiresEarlierBillingRuntime(t *testing.T) {
	stores := []struct {
		store        billing.Store
		subscription string
		transaction  string
		basePlan     string
		completion   string
	}{
		{billing.Apple, "92201", "92201", "", "billing_apple_sandbox_finishes"},
		{billing.Play, "play-fixture-owned", "GPA.1234-5678-9012-34567", "monthly-fixture", "billing_play_sandbox_ack_windows"},
	}
	for _, entry := range stores {
		t.Run(string(entry.store), func(t *testing.T) {
			app, journal, actor := accountDeletionFixture(t)
			ctx := t.Context()
			var owner string
			if err := app.SQL.QueryRowContext(ctx, "SELECT incarnation FROM account_incarnations WHERE user_id=?", actor.UserID).Scan(&owner); err != nil {
				t.Fatal(err)
			}
			if err := billing.Migrate(ctx, journal.store.SQL); err != nil {
				t.Fatal(err)
			}
			runtime, err := billing.StartRuntime(ctx, journal.store.SQL)
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			snapshot := filepath.Join(root, "before-purchase.db")
			if err := app.Backup(ctx, snapshot); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			attempt, err := runtime.Reserve(ctx, owner, billing.Sandbox, entry.store, billing.Monthly, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := runtime.Launch(ctx, attempt, now); err != nil {
				t.Fatal(err)
			}
			period := billing.VerifiedPeriod{
				Store: entry.store, Environment: billing.Sandbox, Binding: attempt.Binding,
				Subscription: entry.subscription, Transaction: entry.transaction, Interval: billing.Monthly,
				StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now,
			}
			if err := runtime.Fulfil(ctx, period); err != nil {
				t.Fatal(err)
			}
			var otherOwner string
			if err := app.SQL.QueryRowContext(ctx, "SELECT incarnation FROM account_incarnations WHERE user_id<>? LIMIT 1", actor.UserID).Scan(&otherOwner); err != nil {
				t.Fatal(err)
			}
			pending, err := runtime.Reserve(ctx, otherOwner, billing.Sandbox, entry.store, billing.Monthly, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := runtime.Launch(ctx, pending, now); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(root, "restored.db")
			options := AccountRestoreOptions{JournalPath: journal.Path, AppSandboxBillingStore: entry.store}
			if _, err := journal.store.SQL.ExecContext(ctx, "DROP TABLE "+entry.completion); err != nil {
				t.Fatal(err)
			}
			if err := Restore(ctx, snapshot, destination, options); !errors.Is(err, ErrLifecycleJournal) {
				t.Fatalf("restore without the selected completion table returned %v", err)
			}
			if err := runtime.CurrentRuntime(ctx); err != nil {
				t.Fatalf("refused restore retired the earlier runtime: %v", err)
			}
			if err := billing.Migrate(ctx, journal.store.SQL); err != nil {
				t.Fatal(err)
			}
			if err := Restore(ctx, snapshot, destination, options); err != nil {
				t.Fatal(err)
			}
			var retained int
			if err := journal.store.SQL.QueryRowContext(ctx, `SELECT count(*) FROM billing_periods p
JOIN billing_subscriptions s USING(environment,store,subscription)
WHERE s.incarnation=? AND p.store=? AND p.proof=? AND p.ends_ns=?`,
				owner, entry.store, entry.transaction, period.PaidThrough.UnixNano()).Scan(&retained); err != nil || retained != 1 {
				t.Fatalf("restore did not retain the original funded period: count=%d err=%v", retained, err)
			}
			if err := runtime.CurrentRuntime(ctx); !errors.Is(err, billing.ErrUnresolved) {
				t.Fatalf("restore left the earlier billing runtime authorized: %v", err)
			}
			if err := runtime.Fulfil(ctx, period); !errors.Is(err, billing.ErrUnresolved) {
				t.Fatalf("earlier runtime remained able to apply a provider result: %v", err)
			}
			current, err := billing.StartRuntime(ctx, journal.store.SQL)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := current.Reserve(ctx, otherOwner, billing.Sandbox, entry.store, billing.Monthly, now); !errors.Is(err, billing.ErrCheckoutBusy) {
				t.Fatalf("restore opened a new purchase for a pending account: %v", err)
			}
			offer := billing.Offer{Store: entry.store, Environment: billing.Sandbox, App: "fixture-app", Product: "monthly", BasePlan: entry.basePlan, Interval: billing.Monthly}
			verifier := premiumRestoreVerifier{proof: billing.ProviderProof{App: offer.App, Product: offer.Product, BasePlan: offer.BasePlan, Region: "BEL", Period: period}}
			if _, err := current.RestoreWithFence(ctx, otherOwner, entry.store, billing.Sandbox, []billing.Offer{offer}, entry.transaction, verifier, nil); !errors.Is(err, billing.ErrPurchaseBinding) {
				t.Fatalf("a different account could claim the funded period: %v", err)
			}
			if _, err := current.RestoreWithFence(ctx, owner, entry.store, billing.Sandbox, []billing.Offer{offer}, entry.transaction, verifier, nil); err != nil {
				t.Fatalf("the original owner could not reverify the funded period: %v", err)
			}
		})
	}
}

type premiumRestoreVerifier struct{ proof billing.ProviderProof }

func (v premiumRestoreVerifier) Verify(context.Context, string) (billing.ProviderProof, error) {
	return v.proof, nil
}

func (v premiumRestoreVerifier) VerifyExisting(context.Context, string) (billing.ProviderProof, error) {
	return v.proof, nil
}

func TestPremiumRestoreRejectsIncompleteBillingJournalBeforeReconciliation(t *testing.T) {
	t.Run("missing_registry", func(t *testing.T) {
		assertBillingRestorePreflight(t, "DROP TABLE billing_apple_attested_keys")
	})
	t.Run("missing_rotation_column", func(t *testing.T) {
		assertBillingRestorePreflight(t, "ALTER TABLE billing_play_polls RENAME COLUMN lease_ns TO previous_lease_ns")
	})
}

func assertBillingRestorePreflight(t *testing.T, change string) {
	t.Helper()
	app, journal, actor := accountDeletionFixture(t)
	ctx := t.Context()
	if err := billing.Migrate(ctx, journal.store.SQL); err != nil {
		t.Fatal(err)
	}
	runtime, err := billing.StartRuntime(ctx, journal.store.SQL)
	if err != nil {
		t.Fatal(err)
	}
	const operation = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var owner string
	if err := app.SQL.QueryRowContext(ctx, "SELECT incarnation FROM account_incarnations WHERE user_id=?", actor.UserID).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if err := journal.PrepareDeletion(ctx, operation, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := app.SQL.ExecContext(ctx, "INSERT INTO lifecycle_operations(operation,incarnation,created_ns) VALUES(?,?,1)", operation, owner); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	snapshot := filepath.Join(root, "source.db")
	if err := app.Backup(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.store.SQL.ExecContext(ctx, change); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "destination.db")
	if err := Restore(ctx, snapshot, destination, AccountRestoreOptions{JournalPath: journal.Path}); !errors.Is(err, ErrLifecycleJournal) {
		t.Fatalf("restore accepted incomplete billing schema: %v", err)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("restore published a database with incomplete billing storage: %v", err)
	}
	var state string
	if err := journal.store.SQL.QueryRowContext(ctx, "SELECT state FROM lifecycle_deletions WHERE operation=?", operation).Scan(&state); err != nil || state != "prepared" {
		t.Fatalf("refused restore changed the marker to %q: %v", state, err)
	}
	if err := runtime.CurrentRuntime(ctx); err != nil {
		t.Fatalf("refused restore replaced the generation: %v", err)
	}
}

func TestPremiumRestoreReconcilesPreparedBillingDeletion(t *testing.T) {
	app, journal, actor := accountDeletionFixture(t)
	ctx := t.Context()
	if err := billing.Migrate(ctx, journal.store.SQL); err != nil {
		t.Fatal(err)
	}
	runtime, err := billing.StartRuntime(ctx, journal.store.SQL)
	if err != nil {
		t.Fatal(err)
	}
	var owner string
	if err := app.SQL.QueryRowContext(ctx, "SELECT incarnation FROM account_incarnations WHERE user_id=?", actor.UserID).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	attempt, err := runtime.Reserve(ctx, owner, billing.Sandbox, billing.Apple, billing.Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Launch(ctx, attempt, now); err != nil {
		t.Fatal(err)
	}
	period := billing.VerifiedPeriod{
		Store: billing.Apple, Environment: billing.Sandbox, Binding: attempt.Binding,
		Subscription: "93301", Transaction: "93301", Interval: billing.Monthly,
		StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now,
	}
	if err := runtime.Fulfil(ctx, period); err != nil {
		t.Fatal(err)
	}
	const operation = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := journal.PrepareDeletion(ctx, operation, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := app.SQL.ExecContext(ctx, "INSERT INTO lifecycle_operations(operation,incarnation,created_ns) VALUES(?,?,1)", operation, owner); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	snapshot := filepath.Join(root, "source.db")
	if err := app.Backup(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, snapshot, filepath.Join(root, "destination.db"), AccountRestoreOptions{JournalPath: journal.Path}); err != nil {
		t.Fatal(err)
	}
	var state string
	var grants, replayMarkers int
	if err := journal.store.SQL.QueryRowContext(ctx, `SELECT state,
 (SELECT count(*) FROM billing_attempts WHERE incarnation=?),
 (SELECT count(*) FROM billing_replay_markers)
 FROM lifecycle_deletions WHERE operation=?`, owner, operation).Scan(&state, &grants, &replayMarkers); err != nil {
		t.Fatal(err)
	}
	if state != "committed" || grants != 0 || replayMarkers != 3 {
		t.Fatalf("restore did not commit the billing purge with its marker: state=%s grants=%d replay=%d", state, grants, replayMarkers)
	}
}
