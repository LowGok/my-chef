package billing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestAppPlayAcknowledgementRechecksOwnerAndRetryAtSubmission(t *testing.T) {
	for _, path := range []string{"notice", "poll", "shared-retry"} {
		t.Run(path, func(t *testing.T) {
			db, j, now := fixture(t)
			ctx := t.Context()
			a, err := j.Reserve(ctx, owner, Sandbox, Play, Monthly, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := j.Launch(ctx, a, now); err != nil {
				t.Fatal(err)
			}
			const token = "fixture-protected-purchase"
			offer := Offer{Store: Play, Environment: Sandbox, App: AppSandboxBundle, Product: "fixture.premium", BasePlan: "monthly", Interval: Monthly}
			proof := ProviderProof{App: offer.App, Product: offer.Product, BasePlan: offer.BasePlan, Region: "BE",
				Period: VerifiedPeriod{Store: Play, Environment: Sandbox, Binding: a.Binding, Subscription: playTokenDigest(token),
					Transaction: "GPA.1234-5678-9012-34567", Interval: Monthly, StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now}}
			inbox, err := NewPlayInbox(j, Sandbox, []Offer{offer}, restoreProvider{proof: proof}, bytes.Repeat([]byte{7}, 32))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := inbox.ReconcileCheckout(ctx, owner, a, offer, token, func(write func() error) error { return write() }); err != nil {
				t.Fatal(err)
			}
			if path == "shared-retry" {
				if err := inbox.Retain(ctx, PlayNotice{ID: "store-delivery", Token: token}, now); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, "UPDATE billing_play_notices SET due_ns=0"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "UPDATE billing_play_polls SET due_ns=0"); err != nil {
				t.Fatal(err)
			}

			live := true
			gets, posts := 0, 0
			provider, err := NewPlayProvider(PlayConfig{Package: offer.App, Product: offer.Product, MonthlyBasePlan: offer.BasePlan, AnnualBasePlan: "annual",
				Environment: Sandbox, AccessToken: func(context.Context) (string, error) { return "offline-token", nil }},
				&http.Client{Transport: playTestTransport(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPost {
						posts++
						if path == "shared-retry" {
							return nil, errors.New("synthetic transport lost the reply")
						}
						return playTestReply(http.StatusOK, "{}"), nil
					}
					gets++
					// The provider read has been submitted. Model deletion completing
					// before its pending-state response reaches the worker.
					if path != "shared-retry" {
						live = false
					}
					return playTestReply(http.StatusOK, fmt.Sprintf(`{"kind":"androidpublisher#subscriptionPurchaseV2","testPurchase":{},
"regionCode":"BE","subscriptionState":"SUBSCRIPTION_STATE_ACTIVE","acknowledgementState":"ACKNOWLEDGEMENT_STATE_PENDING",
"externalAccountIdentifiers":{"obfuscatedExternalAccountId":%q},
"lineItems":[{"productId":%q,"offerDetails":{"basePlanId":%q},"autoRenewingPlan":{}}]}`, a.Binding, offer.Product, offer.BasePlan)), nil
				})}, nil)
			if err != nil {
				t.Fatal(err)
			}
			withOwner := func(_ context.Context, who string, work func() error) error {
				if who != owner || !live {
					return ErrPurchaseBinding
				}
				return work()
			}
			ctx = WithProviderSubmission(WithWorkerRetention(ctx, owner, withOwner),
				func(context.Context) (func(), error) { return func() {}, nil })
			worker := PlayReconciler{Inbox: inbox, Acknowledge: provider.Acknowledge, WithLiveOwner: withOwner, Now: func() time.Time { return now }}
			worker.beginAckOwner = func(_ context.Context, who string) (func(), error) {
				if who != owner || !live {
					return nil, ErrPurchaseBinding
				}
				return func() {}, nil
			}
			run := worker.RunBatch
			if path == "poll" {
				run = worker.PollKnown
			}
			if path == "shared-retry" {
				if _, err := worker.RunBatch(ctx); err != nil {
					t.Fatal(err)
				}
				restarted, err := StartRuntime(ctx, db)
				if err != nil {
					t.Fatal(err)
				}
				worker.Inbox, err = NewPlayInbox(restarted, Sandbox, []Offer{offer}, restoreProvider{proof: proof}, bytes.Repeat([]byte{7}, 32))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := worker.PollKnown(ctx); err != nil {
					t.Fatal(err)
				}
				if gets != 3 || posts != 1 {
					t.Fatalf("notice, RTDN and polling bypassed the same retry interval: gets=%d posts=%d", gets, posts)
				}
				now = now.Add(playAckRetry)
				if _, err := worker.RunBatch(ctx); err != nil || posts != 2 {
					t.Fatalf("no single retry at the persisted deadline: posts=%d err=%v", posts, err)
				}
				var retry int64
				var attempts int
				if err := db.QueryRowContext(ctx, "SELECT retry_ns,attempts FROM billing_play_sandbox_ack_windows").Scan(&retry, &attempts); err != nil || attempts != 2 || retry != timeNS(now.Add(2*playAckRetry)) {
					t.Fatalf("the second submission did not extend the shared delay: deadline=%d attempts=%d err=%v", retry, attempts, err)
				}
				return
			}
			if _, err := run(ctx); !errors.Is(err, ErrPurchaseBinding) || gets != 1 || posts != 0 {
				t.Fatalf("worker sent an acknowledgement after deletion: gets=%d posts=%d result=%v", gets, posts, err)
			}
		})
	}
}
