package billing

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAppSandboxPlayForegroundHandoff(t *testing.T) {
	for _, route := range []string{"checkout", "restore", "preview"} {
		t.Run(route, func(t *testing.T) {
			db, j, now := fixture(t)
			ctx := t.Context()
			interval := Monthly
			app := AppSandboxBundle
			if route == "restore" {
				interval = Annual
			}
			if route == "preview" {
				app = "com.gkldevelopment.mychef.preview"
			}
			a, err := j.Reserve(ctx, owner, Sandbox, Play, interval, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := j.Launch(ctx, a, now); err != nil {
				t.Fatal(err)
			}
			const token = "fixture-protected-purchase"
			offer := Offer{Store: Play, Environment: Sandbox, App: app, Product: "fixture.premium", BasePlan: string(interval), Interval: interval}
			proof := ProviderProof{App: app, Product: offer.Product, BasePlan: offer.BasePlan, Region: "BE",
				Period: VerifiedPeriod{Store: Play, Environment: Sandbox, Binding: a.Binding, Subscription: playTokenDigest(token),
					Transaction: "GPA.1234-5678-9012-34567", Interval: interval, StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now}}
			provider := restoreProvider{proof: proof}
			inbox, err := NewPlayInbox(j, Sandbox, []Offer{offer}, provider, bytes.Repeat([]byte{7}, 32))
			if err != nil {
				t.Fatal(err)
			}
			if route != "preview" {
				if _, err := inbox.ReconcileCheckout(ctx, owner, a, offer, token, nil); !errors.Is(err, ErrPurchaseBinding) {
					t.Fatal("unfenced app checkout reached Play", err)
				}
				if _, err := inbox.Restore(ctx, owner, token, nil); !errors.Is(err, ErrPurchaseBinding) {
					t.Fatal("unfenced app restore reached Play", err)
				}
			}
			fence := func(write func() error) error { return write() }
			submit := func() (CheckoutResult, error) {
				if route == "restore" {
					return inbox.Restore(ctx, owner, token, fence)
				}
				return inbox.ReconcileCheckout(ctx, owner, a, offer, token, fence)
			}
			if route != "preview" {
				if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_notice BEFORE INSERT ON billing_play_notices
 BEGIN SELECT RAISE(ABORT,'synthetic notice failure'); END`); err != nil {
					t.Fatal(err)
				}
				if result, err := submit(); err == nil || result.ServerCompletionScheduled || result.CompleteStoreTransaction {
					t.Fatalf("failed scheduling returned a completion signal: %+v %v", result, err)
				}
				if grant, err := j.Active(ctx, owner, Sandbox, now); err != nil || grant != nil {
					t.Fatalf("grant survived a rolled-back acknowledgement queue: %+v %v", grant, err)
				}
				if _, err := db.ExecContext(ctx, "DROP TRIGGER reject_notice"); err != nil {
					t.Fatal(err)
				}
			}
			result, err := submit()
			if result.ServerCompletionScheduled != (route != "preview") || result.CompleteStoreTransaction != (route == "preview") || err != nil {
				t.Fatalf("wrong completion ownership: %+v %v", result, err)
			}
			if route == "preview" {
				var n int
				if err := db.QueryRowContext(ctx, "SELECT count(*) FROM billing_play_notices").Scan(&n); err != nil || n != 0 {
					t.Fatalf("Preview unexpectedly scheduled server acknowledgement: %d %v", n, err)
				}
				return
			}
			result, err = submit()
			if err != nil || !result.ServerCompletionScheduled || result.CompleteStoreTransaction {
				t.Fatalf("foreground replay lost its committed acknowledgement: %+v %v", result, err)
			}
			var id, state string
			var ciphertext []byte
			var due int64
			if err := db.QueryRowContext(ctx, "SELECT event_id,state,ciphertext,due_ns FROM billing_play_notices").Scan(&id, &state, &ciphertext, &due); err != nil ||
				state != "ready" || !strings.HasPrefix(id, "app-foreground/") || pubsubMessage.MatchString(id) || bytes.Contains(ciphertext, []byte(token)) {
				t.Fatalf("invalid server work item state=%q: %v", state, err)
			}
			var count int
			if err := db.QueryRowContext(ctx, "SELECT count(*) FROM billing_play_notices").Scan(&count); err != nil || count != 1 {
				t.Fatalf("foreground replay duplicated work: %d %v", count, err)
			}
			calls := 0
			active := true
			withOwner := func(_ context.Context, who string, work func() error) error {
				if !active || who != owner {
					return ErrPurchaseBinding
				}
				return work()
			}
			worker := PlayReconciler{Inbox: inbox, Now: func() time.Time { return time.Unix(0, due) }, WithLiveOwner: withOwner,
				Acknowledge: func(_ context.Context, receivedToken, binding string) error {
					calls++
					if receivedToken != token || binding != a.Binding {
						t.Fatal("worker lost its original binding")
					}
					entitlement, err := j.Active(ctx, owner, Sandbox, now)
					if err != nil || entitlement == nil || entitlement.Transaction != proof.Period.Transaction {
						t.Fatalf("provider acknowledgement preceded durable entitlement: %v", err)
					}
					if route == "restore" {
						active = false // The reply arrives after withdrawal.
					}
					return nil
				}}
			worker.beginAckOwner = func(context.Context, string) (func(), error) { return func() {}, nil }
			workerCtx := WithProviderSubmission(WithWorkerRetention(ctx, owner, withOwner),
				func(context.Context) (func(), error) { return func() {}, nil })
			batch, err := worker.RunBatch(workerCtx)
			if route == "checkout" {
				if err != nil || batch.Processed != 1 || calls != 1 {
					t.Fatalf("worker could not settle the live Checkout: %+v %d %v", batch, calls, err)
				}
				if err := db.QueryRowContext(ctx, "SELECT state FROM billing_play_notices").Scan(&state); err != nil || state != "done" {
					t.Fatalf("acknowledged Play work stayed open: %q %v", state, err)
				}
				result, err = submit()
				if err != nil || !result.ServerCompletionScheduled || result.CompleteStoreTransaction {
					t.Fatalf("replay lost acknowledged completion: %+v %v", result, err)
				}
				if batch, err := worker.RunBatch(workerCtx); err != nil || batch.Processed != 0 || calls != 1 {
					t.Fatalf("replay redelivered acknowledged work: %+v %d %v", batch, calls, err)
				}
				return
			}
			if !errors.Is(err, ErrPurchaseBinding) || calls != 1 {
				t.Fatalf("late Play reply did not stop at withdrawal: %d %v", calls, err)
			}
			if _, err := worker.RunBatch(workerCtx); !errors.Is(err, ErrPurchaseBinding) || calls != 1 {
				t.Fatalf("withdrawn worker managed to send another acknowledgement: %d %v", calls, err)
			}
			if err := db.QueryRowContext(ctx, "SELECT state FROM billing_play_notices").Scan(&state); err != nil || state != "ready" {
				t.Fatalf("late Play response settled a revoked window: %q %v", state, err)
			}
			if _, err := db.ExecContext(ctx, "UPDATE billing_play_notices SET state='failed' WHERE event_id=?", id); err != nil {
				t.Fatal(err)
			}
			result, err = submit()
			if err != nil || result.ServerCompletionScheduled || result.CompleteStoreTransaction {
				t.Fatalf("failed acknowledgement advertised completion on replay: %+v %v", result, err)
			}
		})
	}
}
