package billing

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"
)

func TestPublicCheckoutRecoveryUsesAuthorizedOfferAcrossCatalogChange(t *testing.T) {
	for _, store := range []Store{Apple, Play} {
		for _, flow := range []string{"foreground", "restore"} {
			t.Run(string(store)+"/"+flow, func(t *testing.T) {
				db, _, now := fixture(t)
				ctx := t.Context()
				j, err := StartRuntime(ctx, db)
				if err != nil {
					t.Fatal(err)
				}
				original := Offer{Store: store, Environment: Production, App: AppSandboxBundle, Product: "approved-original", Interval: Monthly}
				rotated := original
				rotated.Product = "approved-replacement"
				region := "BEL"
				if store == Play {
					original.BasePlan, rotated.BasePlan = "original-monthly", "replacement-monthly"
					region = "BE"
				}
				family := "0123456789abcdef0123456789abcdef"
				oldScope := sha256.Sum256([]byte("original paired release evidence"))
				newScope := sha256.Sum256([]byte("replacement paired release evidence"))
				rev, err := j.ChangePublicCheckout(ctx, 0, oldScope, true)
				if err != nil {
					t.Fatal(err)
				}
				a, err := j.ReservePublicCheckout(ctx, owner, family, original, rev, oldScope, now)
				if err != nil {
					t.Fatal(err)
				}
				if err := j.authorizePublicCheckout(ctx, j.db, owner, family, a, original, rev, oldScope, now); err != nil {
					t.Fatal(err)
				}
				rev, err = j.ChangePublicCheckout(ctx, rev, [sha256.Size]byte{}, false)
				if err != nil {
					t.Fatal(err)
				}
				j, err = StartRuntime(ctx, db)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := j.ChangePublicCheckout(ctx, rev, newScope, true); err != nil {
					t.Fatal(err)
				}
				currentOffers := []Offer{rotated}
				proof := ProviderProof{App: original.App, Product: original.Product, BasePlan: original.BasePlan, Region: region,
					Period: VerifiedPeriod{Store: store, Environment: Production, Interval: Monthly, Binding: a.Binding,
						Subscription: "synthetic-original-lineage", Transaction: "synthetic-first-order",
						StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now.Add(time.Second)}}
				reconcile := func(receipt ProviderProof) (CheckoutResult, error) {
					provider := restoreProvider{proof: receipt}
					if flow == "restore" {
						return j.RestoreWithFence(ctx, owner, store, Production, currentOffers, "synthetic-receipt", provider, nil)
					}
					return j.ReconcileCheckout(ctx, owner, a, rotated, "synthetic-receipt", provider)
				}
				wrong := proof
				wrong.Product, wrong.BasePlan = rotated.Product, rotated.BasePlan
				if result, err := reconcile(wrong); !errors.Is(err, ErrPurchaseBinding) || result.CompleteStoreTransaction {
					t.Fatalf("replacement catalog rewrote an already-authorized purchase: %v", err)
				}
				if err := j.Fulfil(ctx, proof.Period); !errors.Is(err, ErrPurchaseBinding) {
					t.Fatalf("the period alone bypassed the original public offer: %v", err)
				}
				foreign := proof
				foreign.App = "com.example.preview"
				if result, err := reconcile(foreign); !errors.Is(err, ErrPurchaseBinding) || result.CompleteStoreTransaction {
					t.Fatalf("a different app claimed the purchase: %v", err)
				}
				for range 2 {
					if result, err := reconcile(proof); err != nil || !result.CompleteStoreTransaction {
						t.Fatalf("the authorized offer could not be recovered: %v", err)
					}
				}
				var periods int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM billing_periods`).Scan(&periods); err != nil || periods != 1 {
					t.Fatalf("replay changed the number of paid periods: %d %v", periods, err)
				}
				renewed := proof
				renewed.Region = "another-storefront"
				renewed.Period.Transaction = "synthetic-original-renewal"
				renewed.Period.StartsAt = proof.Period.PaidThrough
				renewed.Period.PaidThrough = renewed.Period.StartsAt.Add(time.Hour)
				renewed.Period.ObservedAt = renewed.Period.StartsAt
				if result, err := j.RestoreWithFence(ctx, owner, store, Production, currentOffers, "synthetic-renewal",
					restoreProvider{proof: renewed, checkErr: ErrPurchaseBinding}, nil); err != nil || !result.CompleteStoreTransaction {
					t.Fatalf("a verified original-product renewal failed after catalog and storefront changed: %v", err)
				}
			})
		}
	}
}

func TestPublicCheckoutRecoveryPlayPendingAndNoticesKeepOriginalTerms(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	j, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	family := "0123456789abcdef0123456789abcdef"
	original := Offer{Store: Play, Environment: Production, App: AppSandboxBundle, Product: "approved-original", BasePlan: "annual", Interval: Annual}
	rotated := original
	rotated.Product, rotated.BasePlan = "approved-replacement", "new-annual"
	scope := sha256.Sum256([]byte("original paired release evidence"))
	revision, err := j.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	a, err := j.ReservePublicCheckout(ctx, owner, family, original, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.authorizePublicCheckout(ctx, j.db, owner, family, a, original, revision, scope, now); err != nil {
		t.Fatal(err)
	}
	if _, err := j.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false); err != nil {
		t.Fatal(err)
	}
	const token = "fixture-provider-play-token"
	period := VerifiedPeriod{Store: Play, Environment: Production, Interval: Annual, Binding: a.Binding,
		Subscription: playTokenDigest(token), Transaction: "GPA.1234-5678-9012-34567",
		StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now.Add(time.Second)}
	provider := restoreProvider{proof: ProviderProof{App: original.App, Product: original.Product, BasePlan: original.BasePlan, Region: "BE", Period: period}}
	key := sha256.Sum256([]byte("disposable Play journal key"))
	inbox, err := NewPlayInbox(j, Production, []Offer{rotated}, provider, key[:])
	if err != nil {
		t.Fatal(err)
	}
	pending := playSignup{offer: original, binding: a.Binding, digest: period.Subscription, observed: now}
	if err := inbox.retainSignup(ctx, &pending, token, owner, nil); err != nil {
		t.Fatalf("original pending purchase was lost after a catalog change: %v", err)
	}
	wrong := pending
	wrong.offer, wrong.cancelled = rotated, true
	if err := inbox.retainSignup(ctx, &wrong, token, owner, nil); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatalf("different terms cancelled the original purchase: %v", err)
	}
	if err := inbox.Retain(ctx, PlayNotice{ID: "5748392027", Token: token}, now); err != nil {
		t.Fatalf("authorized purchase notice was lost after a catalog change: %v", err)
	}
	var state string
	if err := db.QueryRowContext(ctx, `SELECT state FROM billing_play_notices WHERE event_id='5748392027'`).Scan(&state); err != nil || state != "ready" {
		t.Fatalf("notice must be durable and available to the worker: %q, %v", state, err)
	}
	acknowledged := false
	worker := PlayReconciler{Inbox: inbox, Now: func() time.Time { return now },
		WithLiveOwner: func(_ context.Context, who string, commit func() error) error {
			if who != owner {
				t.Fatal("Play worker changed account")
			}
			return commit()
		}, Acknowledge: func(_ context.Context, reference, binding string) error {
			if reference != token || binding != a.Binding {
				t.Fatal("Play worker acknowledged a different purchase")
			}
			if active, err := j.Active(ctx, owner, Production, now); err != nil || active == nil {
				t.Fatalf("Play acknowledgment preceded durable fulfillment: %v", err)
			}
			acknowledged = true
			return nil
		}}
	if batch, err := worker.RunBatch(ctx); err != nil || batch.Processed != 1 || batch.Failed != 0 || !acknowledged {
		t.Fatalf("Play worker lost the approved original offer: %+v %v", batch, err)
	}
}

func TestPublicCheckoutRecoveryAppleNoticeRetainsAuthorizedOffer(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	j, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	family := "0123456789abcdef0123456789abcdef"
	original := Offer{Store: Apple, Environment: Production, App: AppSandboxBundle, Product: "approved-original", Interval: Monthly}
	rotated := original
	rotated.Product = "approved-replacement"
	scope := sha256.Sum256([]byte("original paired release evidence"))
	revision, err := j.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	a, err := j.ReservePublicCheckout(ctx, owner, family, original, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.authorizePublicCheckout(ctx, j.db, owner, family, a, original, revision, scope, now); err != nil {
		t.Fatal(err)
	}
	if _, err := j.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false); err != nil {
		t.Fatal(err)
	}
	notice := AppleNotice{Environment: Production, ID: "99887766-5544-4321-8123-4567890abcde", Binding: a.Binding, Transaction: "123456"}
	if err := j.EnqueueAppleNotice(ctx, notice, now); err != nil {
		t.Fatal(err)
	}
	j, err = StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	period := VerifiedPeriod{Store: Apple, Environment: Production, Interval: Monthly, Binding: a.Binding,
		Subscription: "123456", Transaction: notice.Transaction, StartsAt: now,
		PaidThrough: now.Add(time.Hour), ObservedAt: now}
	runner := AppleReconciler{Journal: j, Environment: Production, Offers: []Offer{rotated},
		Provider: restoreProvider{proof: ProviderProof{App: original.App, Product: original.Product, Region: "BEL", Period: period}},
		Now:      func() time.Time { return now }, WithLiveOwner: func(_ context.Context, who string, commit func() error) error {
			if who != owner {
				t.Fatal("Apple worker changed account")
			}
			return commit()
		}}
	if batch, err := runner.RunBatch(ctx); err != nil || batch.Processed != 1 || batch.Failed != 0 {
		t.Fatalf("Apple notice did not reconcile: %+v %v", batch, err)
	}
	if active, err := j.Active(ctx, owner, Production, now); err != nil || active == nil || active.Transaction != notice.Transaction {
		t.Fatalf("Apple notice lost the authorized offer after restart: %v", err)
	}
}
