package billing

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPublicAppleNoticeFinishesAfterCheckoutStopAndRestart(t *testing.T) {
	testPublicAppleWorker(t, "")
}

func TestPublicAppleProofStopsWhenDeletionWinsBeforeSubmission(t *testing.T) {
	for _, stage := range []AppleStage{AppleNoticeQueue, AppleKnownSubscriptions} {
		t.Run(string(stage), func(t *testing.T) {
			testPublicAppleWorker(t, stage)
		})
	}
}

func testPublicAppleWorker(t *testing.T, deleteDuring AppleStage) {
	t.Helper()
	db, _, now := fixture(t)
	ctx := t.Context()
	j, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	offer := Offer{Store: Apple, Environment: Production, App: AppSandboxBundle, Product: "premium-monthly", Interval: Monthly}
	scope := sha256.Sum256([]byte("approved synthetic production build"))
	family := "0123456789abcdef0123456789abcdef"
	revision, err := j.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	a, err := j.ReservePublicCheckout(ctx, owner, family, offer, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.authorizePublicCheckout(ctx, j.db, owner, family, a, offer, revision, scope, now); err != nil {
		t.Fatal(err)
	}
	if _, err := j.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false); err != nil {
		t.Fatal(err)
	}
	notice := AppleNotice{Environment: Production, ID: "99887766-5544-4321-8123-4567890abc01", Binding: a.Binding, Transaction: "123456"}

	roots, chain, key := appleChainFixture(t, now, true)
	signed := appleSignFixture(t, map[string]any{"alg": "ES256", "x5c": chain}, map[string]any{
		"bundleId": AppSandboxBundle, "subscriptionGroupIdentifier": "group-1", "productId": offer.Product,
		"transactionId": notice.Transaction, "originalTransactionId": notice.Transaction, "appAccountToken": a.Binding,
		"environment": "Production", "storefront": "BEL", "type": "Auto-Renewable Subscription", "inAppOwnershipType": "PURCHASED",
		"purchaseDate": now.UnixMilli(), "expiresDate": now.Add(time.Hour).UnixMilli(), "signedDate": now.UnixMilli(),
		"currency": "EUR", "price": 6990,
	}, key)
	body, err := json.Marshal(map[string]string{"signedTransactionInfo": signed})
	if err != nil {
		t.Fatal(err)
	}
	var history []byte
	finishes, historyReads, transactionReads := 0, 0, 0
	holdOwner := false
	activeOffer := offer
	activeOffer.Product = "premium-monthly-new"
	p, err := NewAppleProvider(AppleConfig{BundleID: AppSandboxBundle, AppAppleID: 6838474400, GroupID: "group-1",
		Environment: Production, Issuer: "00000000-0000-0000-0000-000000000001", KeyID: "ABCDEFGHIJ",
		Key: key, Roots: roots, Products: map[string]Interval{activeOffer.Product: Monthly, "premium-yearly": Annual},
		HistoricalProducts: map[string]Interval{offer.Product: Monthly}},
		&http.Client{Transport: appleTransport(func(req *http.Request) (*http.Response, error) {
			path := "/inApps/v1/transactions/" + notice.Transaction
			if req.URL.Host != appleProductionHost {
				t.Fatal("wrong provider host")
			}
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/inApps/v1/notifications/history":
				historyReads++
				if req.URL.RawQuery != "" || !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
					t.Fatal("notification history request lost its trusted binding")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(history)))}, nil
			case req.Method == http.MethodGet && req.URL.Path == path:
				if !holdOwner {
					t.Fatal("account-specific Apple read sent without the original owner")
				}
				transactionReads++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			case req.Method == http.MethodPost && req.URL.Path == path+"/finish":
				active, err := j.Active(ctx, owner, Production, now)
				if err != nil || active == nil || active.Transaction != notice.Transaction || !holdOwner {
					t.Fatal("completion escaped the durable live-owner grant", err)
				}
				finishes++
				if finishes == 1 {
					return nil, errors.New("synthetic response lost")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
			default:
				t.Fatalf("unexpected provider method or path: %s %s", req.Method, req.URL.Path)
				return nil, ErrStoreUnavailable
			}
		})}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	signedNotice := appleSignFixture(t, map[string]any{"alg": "ES256", "x5c": chain}, map[string]any{
		"notificationUUID": notice.ID, "version": "2.0", "signedDate": now.UnixMilli(),
		"data": map[string]any{"appAppleId": 6838474400, "bundleId": AppSandboxBundle,
			"environment": "Production", "signedTransactionInfo": signed},
	}, key)
	history, err = json.Marshal(map[string]any{
		"hasMore": false, "notificationHistory": []map[string]string{{"signedPayload": signedNotice}},
	})
	if err != nil {
		t.Fatal(err)
	}
	withOwner := func(_ context.Context, actual string, commit func() error) error {
		if actual != owner {
			return ErrPurchaseBinding
		}
		return commit()
	}
	beginOwner := func(_ context.Context, actual string) (func(), error) {
		if actual != owner {
			return nil, ErrPurchaseBinding
		}
		if blocked, err := ownerFenced(ctx, db, actual); err != nil || blocked {
			return nil, ErrPurchaseBinding
		}
		holdOwner = true
		return func() { holdOwner = false }, nil
	}
	_, unstarted, _ := fixture(t)
	if _, err := NewPublicAppleNoticeReconciler(ctx, unstarted, p, []Offer{activeOffer}, withOwner, beginOwner); err == nil {
		t.Fatal("an unstarted journal was allowed to prepare production completion")
	}
	if _, err := NewPublicAppleNoticeReconciler(ctx, j, p, []Offer{offer}, withOwner, beginOwner); err == nil {
		t.Fatal("a retired SKU was admitted as an active offer")
	}
	checksUntilDeletion := 0
	admit := func(context.Context) (func(), error) {
		if checksUntilDeletion > 0 {
			checksUntilDeletion--
			if checksUntilDeletion == 0 {
				if _, err := db.ExecContext(ctx, `INSERT INTO lifecycle_deletions(incarnation,state) VALUES(?,'committed')`, owner); err != nil {
					t.Fatal(err)
				}
			}
		}
		return func() {}, nil
	}
	newWorker := func() *AppleWorker {
		t.Helper()
		w, err := NewPublicAppleWorker(ctx, p, j, []Offer{activeOffer}, withOwner, beginOwner, admit, nil)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	r, err := NewPublicAppleNoticeReconciler(ctx, j, p, []Offer{activeOffer}, withOwner, beginOwner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.RunBatch(ctx); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("production worker ran without admission", err)
	}
	run := func(w *AppleWorker, want int) {
		t.Helper()
		got, err := w.drain(ctx)
		if err != nil || got.Processed != want || got.Failed != 0 {
			t.Fatalf("unexpected reconciliation results: %+v %v", got, err)
		}
	}
	w := newWorker()
	run(w, 0)
	now = now.Add(2 * time.Minute)
	if _, err := w.history(ctx); err != nil || historyReads != 1 || transactionReads != 0 {
		t.Fatalf("missed first purchase was not discovered through history: history=%d reads=%d err=%v",
			historyReads, transactionReads, err)
	}
	if deleteDuring == AppleNoticeQueue {
		// The stage and proof precheck pass. Deletion wins at wire admission.
		checksUntilDeletion = 3
		run(w, 1)
		if checksUntilDeletion != 0 || transactionReads != 0 || finishes != 0 {
			t.Fatal("a deleted owner's transaction reached the Apple adapter")
		}
		return
	}
	run(w, 1)
	run(w, 0)
	if finishes != 1 {
		t.Fatalf("expected one durable unconfirmed send, got %d", finishes)
	}
	j, err = StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	w = newWorker()
	run(w, 1)
	notice.ID = "99887766-5544-4321-8123-4567890abc02"
	if err := j.EnqueueAppleNotice(ctx, notice, now); err != nil {
		t.Fatal(err)
	}
	run(w, 1)
	var confirmed, attempts int
	if err := db.QueryRowContext(ctx, `SELECT confirmed_ns>0, attempts FROM billing_apple_public_finishes
 WHERE environment='production' AND proof=?`, notice.Transaction).Scan(&confirmed, &attempts); err != nil ||
		confirmed != 1 || attempts != 2 || finishes != 2 || holdOwner {
		t.Fatalf("missing durable exact-once confirmation after retry: confirmed=%d attempts=%d calls=%d err=%v",
			confirmed, attempts, finishes, err)
	}
	if deleteDuring == AppleKnownSubscriptions {
		if _, err := db.ExecContext(ctx, "UPDATE billing_apple_polls SET due_ns=0 WHERE binding=?", notice.Binding); err != nil {
			t.Fatal(err)
		}
		// The stage admits; deletion then wins at the lineage read's submission.
		checksUntilDeletion = 2
		result, err := w.poll(ctx)
		if err != nil || result.Processed != 1 || checksUntilDeletion != 0 {
			t.Fatalf("the deletion race did not reach poll admission: %+v %v", result, err)
		}
	}
}

func TestPublicAppleFinishRequiresExactProviderAndSubmission(t *testing.T) {
	now := time.Now()
	roots, _, key := appleChainFixture(t, now, true)
	valid := AppleConfig{BundleID: AppSandboxBundle, AppAppleID: 6838474400, Environment: Production,
		GroupID: "group-1", Issuer: "00000000-0000-0000-0000-000000000001", KeyID: "ABCDEFGHIJ",
		Key: key, Roots: roots, Products: map[string]Interval{"premium-monthly": Monthly, "premium-yearly": Annual}}
	for _, tt := range []struct {
		name        string
		configure   func(*AppleConfig)
		transaction string
		noFence     bool
		deny        bool
	}{
		{name: "authorized", transaction: "123456"},
		{name: "other app record", transaction: "123456", configure: func(c *AppleConfig) { c.AppAppleID++ }},
		{name: "other bundle", transaction: "123456", configure: func(c *AppleConfig) { c.BundleID = "example.preview" }},
		{name: "sandbox", transaction: "123456", configure: func(c *AppleConfig) { c.Environment = Sandbox }},
		{name: "invalid transaction", transaction: "1/2"},
		{name: "missing submission fence", transaction: "123456", noFence: true},
		{name: "refused submission fence", transaction: "123456", deny: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := valid
			if tt.configure != nil {
				tt.configure(&cfg)
			}
			calls, held := 0, false
			client := &http.Client{Transport: appleTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if !held || req.URL.String() != "https://api.storekit.apple.com/inApps/v1/transactions/123456/finish" ||
					req.Method != http.MethodPost || req.Body != nil || req.ContentLength != 0 ||
					!strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
					t.Fatal("unexpected production finish wire contract")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			p, err := NewAppleProvider(cfg, client, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if !tt.noFence {
				ctx = WithProviderSubmission(ctx, func(context.Context) (func(), error) {
					if tt.deny {
						return nil, ErrPurchaseBinding
					}
					held = true
					return func() { held = false }, nil
				})
			}
			err = p.finishPublicTransaction(ctx, tt.transaction)
			if tt.name == "authorized" {
				if err != nil || calls != 1 || held {
					t.Fatalf("authorized finish failed or retained the fence: calls=%d err=%v", calls, err)
				}
			} else if err == nil || calls != 0 || held {
				t.Fatalf("unapproved call reached the provider: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestPublicAppleFinishWireRejectsUnboundDestination(t *testing.T) {
	url := "https://api.storekit.apple.com/inApps/v1/transactions/123456/finish"
	for _, target := range []string{
		url,
		url + "?unsafe=1",
		strings.Replace(url, ".com/", ".com:443/", 1),
		strings.Replace(url, "123456", "%3123456", 1),
		strings.Replace(url, "api.storekit.apple.com", "api.storekit-sandbox.apple.com", 1),
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if appleFinishRequest(req) {
			// A sandbox finish retains its existing handling. The production-only
			// marker must instead refuse to send a sandbox request.
			if !strings.Contains(target, "sandbox") {
				t.Fatalf("unbound production path admitted: %s", target)
			}
		}
		req = req.WithContext(withPublicAppleFinish(req.Context()))
		if got, want := appleFinishRequest(req), target == url; got != want {
			t.Fatalf("target %s: admitted=%t want=%t", target, got, want)
		}
	}
	req, err := http.NewRequestWithContext(withPublicAppleFinish(t.Context()), http.MethodPost, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response, err := submitProviderRequest(http.DefaultClient, req); response != nil || !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("production finish bypassed the submission fence")
	}
}
