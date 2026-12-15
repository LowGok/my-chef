package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAppSandboxAppleForegroundCommitOwnsCompletionWork(t *testing.T) {
	for _, viaRestore := range []bool{false, true} {
		name := "checkout"
		if viaRestore {
			name = "restore"
		}
		t.Run(name, func(t *testing.T) {
			db, j, now := fixture(t)
			ctx := t.Context()
			a, err := j.Reserve(ctx, owner, Sandbox, Apple, Monthly, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := j.Launch(ctx, a, now); err != nil {
				t.Fatal(err)
			}
			offer := Offer{Store: Apple, Environment: Sandbox, App: AppSandboxBundle, Product: "month", Interval: Monthly}
			proof := ProviderProof{App: offer.App, Product: offer.Product, Region: "BEL", Period: VerifiedPeriod{
				Store: Apple, Environment: Sandbox, Binding: a.Binding, Subscription: "123455", Transaction: "123456",
				Interval: Monthly, StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now}}
			fence := func(write func() error) error { return write() }
			submit := func(who string, proof ProviderProof) (CheckoutResult, error) {
				if viaRestore {
					return j.RestoreAppSandboxApple(ctx, who, []Offer{offer}, proof.Period.Transaction, restoreProvider{proof: proof}, fence)
				}
				return j.ReconcileAppSandboxAppleCheckout(ctx, who, a, offer, proof.Period.Transaction, fakeProvider{proof: proof}, fence)
			}
			assertRows := func(want int) {
				t.Helper()
				for _, table := range []string{"billing_periods", "billing_apple_notices"} {
					var count int
					if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != want {
						t.Fatalf("durable grant and work disagree in %s: %d, want %d: %v", table, count, want, err)
					}
				}
			}
			if _, err := submit("1234567890abcdef1234567890abcdeb", proof); !errors.Is(err, ErrPurchaseBinding) {
				t.Fatal("foreign account reached completion", err)
			}
			if _, err := submit(owner, ProviderProof{App: "com.example.preview", Product: offer.Product, Region: "BEL", Period: proof.Period}); !errors.Is(err, ErrPurchaseBinding) {
				t.Fatal("Preview proof reached new app completion", err)
			}
			if _, err := db.ExecContext(ctx, `CREATE TRIGGER fail_foreground_grant BEFORE INSERT ON billing_periods BEGIN SELECT RAISE(ABORT,'synthetic grant failure'); END`); err != nil {
				t.Fatal(err)
			}
			if result, err := submit(owner, proof); err == nil || result.ServerCompletionScheduled || result.CompleteStoreTransaction {
				t.Fatal("failed grant authorized completion", result, err)
			}
			assertRows(0)
			if _, err := db.ExecContext(ctx, `DROP TRIGGER fail_foreground_grant`); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if result, err := submit(owner, proof); err != nil || !result.ServerCompletionScheduled || result.CompleteStoreTransaction {
					t.Fatal("foreground verification did not give ownership to the worker", result, err)
				}
			}
			assertRows(1)

			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_notices SET due_ns=0`); err != nil {
				t.Fatal(err)
			}
			work, err := j.claimAppleNotice(ctx, Sandbox, now)
			if err != nil || work.Transaction != proof.Period.Transaction || work.Binding != a.Binding {
				t.Fatal("the worker could not claim the exact queued foreground proof", err)
			}
			if paid, err := j.Active(ctx, owner, Sandbox, now); err != nil || paid == nil || paid.Transaction != work.Transaction {
				t.Fatal("foreground completion had no matching durable grant", err)
			}
			if _, err := j.RestoreAppSandboxApple(ctx, owner, []Offer{offer}, work.Transaction, restoreProvider{proof: proof},
				func(func() error) error { return context.Canceled }); !errors.Is(err, context.Canceled) {
				t.Fatal("withdrawn foreground work reached completion", err)
			}
			assertRows(1)
			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_notices SET state='failed',lease='',lease_ns=0 WHERE event_id=?`, work.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO billing_apple_sandbox_finishes(environment,store,proof,attempts)
 VALUES('sandbox','apple',?,?)`, work.Transaction, appleMaxTries); err != nil {
				t.Fatal(err)
			}
			if result, err := submit(owner, proof); err != nil || result.ServerCompletionScheduled || result.CompleteStoreTransaction {
				t.Fatal("exhausted work claimed to be scheduled", result, err)
			}
			assertRows(1)
			if paid, err := j.Active(ctx, owner, Sandbox, now); err != nil || paid == nil || paid.Transaction != work.Transaction {
				t.Fatal("completion exhaustion erased verified access", err)
			}
			var tries int
			if err := db.QueryRowContext(ctx, `SELECT attempts FROM billing_apple_sandbox_finishes WHERE proof=?`,
				work.Transaction).Scan(&tries); err != nil || tries != appleMaxTries {
				t.Fatal("foreground replay reset the completion retry budget", err)
			}

			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_notices SET state='ready' WHERE event_id=?`, work.ID); err != nil {
				t.Fatal(err)
			}
			if result, err := submit(owner, proof); err != nil || result.ServerCompletionScheduled || result.CompleteStoreTransaction {
				t.Fatal("a ready notice bypassed the exhausted transaction", result, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_notices SET state='failed' WHERE event_id=?`, work.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_sandbox_finishes SET attempts=1 WHERE proof=?`, work.Transaction); err != nil {
				t.Fatal(err)
			}
			if result, err := submit(owner, proof); err != nil || result.ServerCompletionScheduled || result.CompleteStoreTransaction {
				t.Fatal("a failed notice bypassed its terminal queue state", result, err)
			}

			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_sandbox_finishes SET confirmed_ns=? WHERE proof=?`,
				now.UnixNano(), work.Transaction); err != nil {
				t.Fatal(err)
			}
			if result, err := submit(owner, proof); err != nil || !result.ServerCompletionScheduled || result.CompleteStoreTransaction {
				t.Fatal("confirmed transaction fell back to the device", result, err)
			}
		})
	}
}
