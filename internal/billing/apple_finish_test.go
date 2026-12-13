package billing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAppSandboxAppleNoticeFinishesOnlyAfterDurableFulfillment(t *testing.T) {
	for _, test := range []struct {
		name, bundle string
		withdraw     bool
		revoke       bool
		foreground   bool
	}{
		{name: "lost response and retry", bundle: AppSandboxBundle},
		{name: "committed foreground checkout without a notification", bundle: AppSandboxBundle, foreground: true},
		{name: "revocation during retry backoff", bundle: AppSandboxBundle, revoke: true},
		{name: "withdraw during finish response", bundle: AppSandboxBundle, withdraw: true},
		{name: "Preview", bundle: "com.example.preview"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bundle := test.bundle
			withdrawn := false
			db, j, now := fixture(t)
			ctx := t.Context()
			a, err := j.Reserve(ctx, owner, Sandbox, Apple, Monthly, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := j.Launch(ctx, a, now); err != nil {
				t.Fatal(err)
			}
			notice := AppleNotice{Environment: Sandbox, ID: "99887766-5544-4321-8123-4567890abc01", Binding: a.Binding, Transaction: "123456"}
			if !test.foreground {
				if err := j.EnqueueAppleNotice(ctx, notice, now); err != nil {
					t.Fatal(err)
				}
			}

			roots, chain, key := appleChainFixture(t, now, true)
			facts := map[string]any{
				"bundleId": bundle, "subscriptionGroupIdentifier": "group-1", "productId": "premium-monthly",
				"transactionId": notice.Transaction, "originalTransactionId": notice.Transaction, "appAccountToken": a.Binding,
				"environment": "Sandbox", "storefront": "BEL", "type": "Auto-Renewable Subscription", "inAppOwnershipType": "PURCHASED",
				"purchaseDate": now.UnixMilli(), "expiresDate": now.Add(time.Hour).UnixMilli(), "signedDate": now.UnixMilli(),
				"currency": "EUR", "price": 6990,
			}
			signedResponse := func() []byte {
				t.Helper()
				signed := appleSignFixture(t, map[string]any{"alg": "ES256", "x5c": chain}, facts, key)
				body, err := json.Marshal(map[string]string{"signedTransactionInfo": signed})
				if err != nil {
					t.Fatal(err)
				}
				return body
			}
			body := signedResponse()
			finishes := 0
			client := &http.Client{Transport: appleTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Scheme != "https" || req.URL.Host != "api.storekit-sandbox.apple.com" ||
					!strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
					t.Fatal("sandbox request lost the exact destination or authentication")
				}
				path := "/inApps/v1/transactions/" + notice.Transaction
				reply := func(status int, content string) (*http.Response, error) {
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(content))}, nil
				}
				switch {
				case req.Method == http.MethodGet && req.URL.Path == path:
					return reply(http.StatusOK, string(body))
				case req.Method == http.MethodPost && req.URL.Path == path+"/finish":
					if bundle != AppSandboxBundle || req.ContentLength != 0 || req.URL.RawQuery != "" {
						t.Fatal("the finish request escaped its exact sandbox scope")
					}
					p, err := j.Active(ctx, owner, Sandbox, now)
					if err != nil || p == nil || p.Transaction != notice.Transaction {
						t.Fatal("Apple finish was attempted before durable fulfillment", err)
					}
					finishes++
					var reserved int
					if err := db.QueryRowContext(ctx, `SELECT attempts FROM billing_apple_sandbox_finishes
 WHERE proof=? AND confirmed_ns=0`, notice.Transaction).Scan(&reserved); err != nil || reserved != finishes {
						t.Fatal("wire send lacked a durable transaction retry slot", err)
					}
					if test.withdraw {
						withdrawn = true
						return reply(http.StatusOK, "")
					}
					if finishes == 1 {
						return nil, errors.New("synthetic lost finish response")
					}
					return reply(http.StatusOK, "")
				default:
					t.Fatalf("unexpected store route: %s %s", req.Method, req.URL.Path)
					return nil, ErrStoreUnavailable
				}
			})}
			p, err := NewAppleProvider(AppleConfig{BundleID: bundle, GroupID: "group-1", Environment: Sandbox,
				Issuer: "00000000-0000-0000-0000-000000000001", KeyID: "ABCDEFGHIJ", Key: key, Roots: roots,
				Products: map[string]Interval{"premium-monthly": Monthly, "premium-yearly": Annual}}, client, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			withOwner := func(_ context.Context, actual string, commit func() error) error {
				if actual != owner || withdrawn {
					return ErrPurchaseBinding
				}
				return commit()
			}
			ctx = WithProviderSubmission(ctx, func(context.Context) (func(), error) {
				if withdrawn {
					return nil, ErrPurchaseBinding
				}
				return func() {}, nil
			})
			ctx = WithWorkerRetention(ctx, owner, withOwner)
			offer := Offer{Store: Apple, Environment: Sandbox, App: bundle, Product: "premium-monthly", Interval: Monthly}
			if test.foreground {
				result, err := j.ReconcileAppSandboxAppleCheckout(ctx, owner, a, offer, notice.Transaction, p,
					func(write func() error) error { return withOwner(ctx, owner, write) })
				if err != nil || !result.ServerCompletionScheduled || result.CompleteStoreTransaction || finishes != 0 {
					t.Fatal("foreground verification did not hand off without sending to Apple", result, err)
				}
				if err := db.QueryRowContext(ctx, `SELECT event_id FROM billing_apple_notices WHERE binding=? AND transaction_id=?`,
					notice.Binding, notice.Transaction).Scan(&notice.ID); err != nil {
					t.Fatal("foreground work was not durably queued", err)
				}
			}
			beginOwner := func(_ context.Context, actual string) (func(), error) {
				if actual != owner || withdrawn {
					return nil, ErrPurchaseBinding
				}
				return func() {}, nil
			}
			drain := func() error {
				t.Helper()
				w, err := NewAppleWorker(p, j, []Offer{offer}, withOwner, beginOwner, nil)
				if err != nil {
					t.Fatal(err)
				}
				_, err = w.drain(ctx)
				return err
			}
			requireDrain := func() {
				t.Helper()
				if err := drain(); err != nil {
					t.Fatal(err)
				}
			}
			// The production worker uses the real wall clock for leases and retry
			// deadlines. Provider time is pinned separately for the signed proof.
			state := func() string {
				t.Helper()
				var value string
				if err := db.QueryRowContext(ctx, `SELECT state FROM billing_apple_notices WHERE event_id=?`, notice.ID).Scan(&value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			if test.withdraw {
				if err := drain(); !errors.Is(err, ErrPurchaseBinding) {
					t.Fatalf("the response outlived its sandbox authority: %v", err)
				}
				var receipts int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM billing_apple_sandbox_finishes WHERE confirmed_ns>0`).Scan(&receipts); err != nil {
					t.Fatal(err)
				}
				if finishes != 1 || receipts != 0 || state() != "ready" {
					t.Fatal("late finish response recorded completion after sandbox withdrawal")
				}
				if err := drain(); !errors.Is(err, ErrPurchaseBinding) || finishes != 1 {
					t.Fatal("withdrawal permitted new completion work")
				}
				return
			}
			if bundle == AppSandboxBundle {
				queued := notice
				queued.ID = "99887766-5544-4321-8123-4567890abc02"
				if err := j.EnqueueAppleNotice(ctx, queued, now); err != nil {
					t.Fatal(err)
				}
			}
			requireDrain()
			if bundle != AppSandboxBundle {
				if finishes != 0 || state() != "done" {
					t.Fatal("Preview completion changed")
				}
				return
			}
			if finishes != 1 || state() != "ready" {
				t.Fatalf("client-closed Apple completion did not send once and retain the uncertain attempt: calls=%d state=%s", finishes, state())
			}
			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_notices SET due_ns=0 WHERE transaction_id=?`, notice.Transaction); err != nil {
				t.Fatal(err)
			}
			requireDrain()
			if finishes != 1 {
				t.Fatal("a due notice ignored the future transaction retry slot")
			}
			var deferred int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM billing_apple_notices n
 JOIN billing_apple_sandbox_finishes f ON f.proof=n.transaction_id
 WHERE n.state='ready' AND n.due_ns=f.due_ns AND n.transaction_id=?`, notice.Transaction).Scan(&deferred); err != nil || deferred != 2 {
				t.Fatal("the queued notices did not share the transaction retry slot", err)
			}
			if test.revoke {
				facts["revocationDate"] = now.Add(time.Second).UnixMilli()
				facts["signedDate"] = now.Add(time.Second).UnixMilli()
				body = signedResponse()
				refund := notice
				refund.ID = "99887766-5544-4321-8123-4567890abc04"
				if err := j.EnqueueAppleNotice(ctx, refund, now); err != nil {
					t.Fatal(err)
				}
				requireDrain()
				period, err := j.Active(ctx, owner, Sandbox, now)
				if err != nil || period != nil || finishes != 1 {
					t.Fatal("Finish backoff delayed entitlement revocation", err)
				}
				return
			}
			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_sandbox_finishes SET due_ns=0 WHERE proof=?`, notice.Transaction); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE billing_apple_notices SET due_ns=0 WHERE transaction_id=?`, notice.Transaction); err != nil {
				t.Fatal(err)
			}
			j, err = StartRuntime(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			requireDrain()
			if finishes != 2 || state() != "done" {
				t.Fatal("confirmed finish did not close the durable notice")
			}
			requireDrain()
			if finishes != 2 {
				t.Fatal("settled notice repeated the Apple request")
			}
			duplicate := notice
			duplicate.ID = "99887766-5544-4321-8123-4567890abc03"
			if err := j.EnqueueAppleNotice(ctx, duplicate, now); err != nil {
				t.Fatal(err)
			}
			requireDrain()
			if finishes != 2 {
				t.Fatal("a second notification repeated confirmed store completion for this transaction")
			}

		})
	}
}

func TestAppleSandboxFinishWireUsesOnlyTheAuthorizedBodylessPOST(t *testing.T) {
	testAppleFinishWire(t, appleSandboxHost, appleProductionHost, t.Context())
}

func TestPublicAppleFinishWireUsesOnlyTheAuthorizedBodylessPOST(t *testing.T) {
	testAppleFinishWire(t, appleProductionHost, appleSandboxHost, withPublicAppleFinish(t.Context()))
}

func testAppleFinishWire(t *testing.T, host, oppositeHost string, base context.Context) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)

	finish := "/inApps/v1/transactions/123456/finish"
	received, reply, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var replyOnce sync.Once
	replyNow := func() { replyOnce.Do(func() { close(reply) }) }
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != finish || r.ContentLength != 0 || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("unexpected finish request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		close(received)
		<-reply
		w.WriteHeader(http.StatusOK)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{raw}, PrivateKey: key}}}
	server.StartTLS()
	defer server.Close()
	defer replyNow()

	var dialed atomic.Int32
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialed.Add(1)
			if addr != host+":443" {
				return nil, errors.New("unexpected fixture dial")
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	ctx := WithProviderSubmission(base, func(context.Context) (func(), error) {
		return func() {}, nil
	})
	for _, url := range []string{
		"https://" + host + finish + "?external=1",
		"https://" + oppositeHost + finish,
		"https://" + host + "/inApps/v1/transactions/../finish",
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if response, err := submitProviderRequest(client, req); response != nil || err == nil {
			t.Fatal("an unrelated bodyless POST escaped its guard")
		}
	}
	if dialed.Load() != 0 {
		t.Fatal("a refused request reached the dialer")
	}

	ctx = WithProviderSubmission(base, func(context.Context) (func(), error) {
		return func() { close(released) }, nil
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+finish, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer synthetic")
	done := make(chan error, 1)
	go func() {
		response, err := submitProviderRequest(client, req)
		if err == nil {
			err = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				err = ErrStoreUnavailable
			}
		}
		done <- err
	}()
	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("authorized empty POST did not reach the TLS peer")
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("the fence outlasted the submitted request")
	}
	replyNow()
	if err := <-done; err != nil || dialed.Load() != 1 {
		t.Fatalf("unexpected result for the one authorized finish: %v", err)
	}
}

func TestAppSandboxAppleNoticeLeaseSerializesEachStoreTransaction(t *testing.T) {
	_, j, now := fixture(t)
	ctx := WithWorkerRetention(t.Context(), owner, func(_ context.Context, _ string, write func() error) error { return write() })
	a, err := j.Reserve(ctx, owner, Sandbox, Apple, Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Launch(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"99887766-5544-4321-8123-4567890abc01", "99887766-5544-4321-8123-4567890abc02"} {
		if err := j.EnqueueAppleNotice(ctx, AppleNotice{Environment: Sandbox, ID: event, Binding: a.Binding, Transaction: "123456"}, now); err != nil {
			t.Fatal(err)
		}
	}
	w, err := j.claimAppleNotice(ctx, Sandbox, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.claimAppleNotice(ctx, Sandbox, now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("a concurrent queue worker could finish the same transaction", err)
	}
	after := now.Add(appleLease)
	recovered, err := j.claimAppleNotice(ctx, Sandbox, after)
	if err != nil || recovered.ID != w.ID || recovered.Lease == w.Lease {
		t.Fatal("an expired crashed lease could not be recovered", err)
	}
}
