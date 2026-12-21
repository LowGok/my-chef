package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

type publicSubscriberProof struct {
	proof        billing.ProviderProof
	beforeLookup func() error
}

func TestPublicAppleCallbackRequiresItsOwnApprovedEdgeAndReadyJournal(t *testing.T) {
	ctx := t.Context()
	a, private := testAPI(t)
	lifecycle, err := a.Store.InitializeLifecycleJournal(ctx, a.Store.Path+".lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lifecycle.Close() })
	calls := 0
	a.Config.PublicSubscriberBilling = &PublicSubscriberBilling{primary: a.Store, lifecycle: lifecycle,
		appleNotifications: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(http.StatusNoContent)
		})}
	access, assertion := publicReviewerEdgeFixture(t)
	valid := assertion(nil)
	var sessions publicReviewerSessions
	entry := a.publicReviewerEntry(&sessions, access)
	probe := func(handler http.Handler, method, path, token string, headers map[string]string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(`{"signedPayload":"synthetic"}`))
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.12")
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Cf-Access-Jwt-Assertion", token)
		}
		for name, value := range headers {
			r.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, rec.Code, want)
		}
	}
	for _, path := range []string{
		publicAppleNotification + "?", publicAppleNotification + "?env=sandbox",
		publicAppleNotification + "/", strings.Replace(publicAppleNotification, "/apple/", "/%61pple/", 1),
		strings.Replace(publicAppleNotification, "/app/", "/preview/", 1),
	} {
		probe(entry, http.MethodPost, path, valid, nil, http.StatusNotFound)
	}
	probe(entry, http.MethodGet, publicAppleNotification, valid, nil, http.StatusNotFound)
	probe(entry, http.MethodPost, publicAppleNotification, "", nil, http.StatusNotFound)
	probe(entry, http.MethodPost, publicAppleNotification,
		assertion(map[string]any{"common_name": "other-edge"}), nil, http.StatusNotFound)
	probe(entry, http.MethodPost, publicAppleNotification, valid, map[string]string{"Cookie": "reviewer=session"}, http.StatusNotFound)
	probe(entry, http.MethodPost, publicAppleNotification, valid, map[string]string{"Authorization": "Bearer synthetic"}, http.StatusNotFound)
	probe(private, http.MethodPost, publicAppleNotification, valid, nil, http.StatusNotFound)
	if calls != 0 {
		t.Fatal("an unapproved route entered the Apple handler")
	}
	// Provider delivery is independent of ordinary app admission.
	for i := range 10000 {
		if !a.limits.allowed("fixture-main-"+strconv.Itoa(i), 1) {
			t.Fatal("could not fill the independent main limiter fixture")
		}
	}
	probe(entry, http.MethodPost, publicAppleNotification, valid, nil, http.StatusNoContent)
	if calls != 1 {
		t.Fatal("the exact service did not reach its Apple handler")
	}
	for i := range 9999 {
		if !a.Config.PublicSubscriberBilling.appleCallbackLimit.allowed("fixture-callback-"+strconv.Itoa(i), 1) {
			t.Fatal("could not fill the independent Apple limiter fixture")
		}
	}
	probe(entry, http.MethodPost, publicAppleNotification, valid, map[string]string{
		publicReviewerClientIPHeader: "192.0.2.13",
	}, http.StatusTooManyRequests)
	a.limits = requestLimits{}
	if !a.limits.allowed("fixture-fresh-preview", 1) {
		t.Fatal("a full Apple pool denied new main API admission")
	}
	if err := lifecycle.PrepareDeletion(ctx, strings.Repeat("a", 32), strings.Repeat("b", 32)); err != nil {
		t.Fatal(err)
	}
	probe(entry, http.MethodPost, publicAppleNotification, valid, nil, http.StatusServiceUnavailable)
	a.Config.PublicSubscriberBilling.appleNotifications = nil
	probe(entry, http.MethodPost, publicAppleNotification, valid, nil, http.StatusNotFound)
	if calls != 1 {
		t.Fatal("disabled or unready configuration invoked the Apple handler")
	}
}

func (p publicSubscriberProof) Verify(ctx context.Context, reference string) (billing.ProviderProof, error) {
	return p.VerifyExisting(ctx, reference)
}

func (p publicSubscriberProof) VerifyExisting(context.Context, string) (billing.ProviderProof, error) {
	if p.beforeLookup != nil {
		if err := p.beforeLookup(); err != nil {
			return billing.ProviderProof{}, err
		}
	}
	return p.proof, nil
}

func TestPublicSubscriberRecoveryIsSeparateFromAppSessions(t *testing.T) {
	for _, platform := range []billing.Store{billing.Apple, billing.Play} {
		t.Run(string(platform), func(t *testing.T) {
			ctx := t.Context()
			a, private := testAPI(t)
			path := filepath.Join(t.TempDir(), "billing.lifecycle")
			initial, err := a.Store.InitializeLifecycleJournal(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if err := initial.Close(); err != nil {
				t.Fatal(err)
			}
			if err := store.MigratePremiumJournal(ctx, a.Store.Path, path); err != nil {
				t.Fatal(err)
			}
			lifecycle, err := a.Store.OpenLifecycleJournal(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lifecycle.Close() })
			var inspect *sql.DB
			if platform == billing.Play {
				inspect, err = sql.Open("sqlite3", "file:"+path+"?_pragma=busy_timeout(5000)")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = inspect.Close() })
			}
			const password = "Disposable subscriber 2026!"
			const reference = "synthetic-provider-reference"
			seed := func(name string) (store.User, string) {
				t.Helper()
				user, err := a.Auth.Register(ctx, auth.Registration{
					Email: name + "@fixture.example.test", Username: name, Password: password, FirstName: "Fixture", LastName: "Subscriber",
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := a.Store.DB.Model(&store.User{}).Where("user_id=?", user.ID).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
					t.Fatal(err)
				}
				account, err := a.Store.AccountProfile(ctx, user)
				if err != nil {
					t.Fatal(err)
				}
				return user, account.AccountInstance
			}
			owner, incarnation := seed("subscriber")
			other, _ := seed("other")
			runtime, err := lifecycle.StartPremiumRuntime(ctx, a.Store)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			attempt, err := runtime.Reserve(ctx, incarnation, billing.Production, platform, billing.Monthly, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := runtime.Launch(ctx, attempt, now); err != nil {
				t.Fatal(err)
			}
			period := billing.VerifiedPeriod{
				Store: platform, Environment: billing.Production, Binding: attempt.Binding, Subscription: "synthetic-lineage",
				Transaction: "synthetic-paid-period", Interval: billing.Monthly, StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now,
			}
			if platform == billing.Play {
				digest := sha256.Sum256([]byte("mychef/play/token/v1\x00" + reference))
				period.Subscription = hex.EncodeToString(digest[:])
			}
			if err := runtime.Fulfil(ctx, period); err != nil {
				t.Fatal(err)
			}
			configured := make(map[billing.Store]PublicSubscriberStore)
			for _, seller := range []billing.Store{billing.Apple, billing.Play} {
				offers := make([]billing.Offer, 0, 2)
				for _, interval := range []billing.Interval{billing.Monthly, billing.Annual} {
					offer := billing.Offer{Store: seller, Environment: billing.Production, App: "dev.mychef.app", Product: string(interval), Interval: interval}
					if seller == billing.Play {
						offer.BasePlan = string(interval)
					}
					offers = append(offers, offer)
				}
				offer := offers[0]
				configured[seller] = PublicSubscriberStore{Offers: offers, Provider: &publicSubscriberProof{
					proof: billing.ProviderProof{App: offer.App, Product: offer.Product, BasePlan: offer.BasePlan, Region: "fixture-region", Period: period},
				}}
			}
			if _, err := NewPublicSubscriberBilling(ctx, a.Store, lifecycle, configured); err == nil {
				t.Fatal("public restore accepted a missing Play inbox key")
			}
			play := configured[billing.Play]
			play.InboxKey = sha256.Sum256([]byte("disposable Play scope key"))
			// This fixture intentionally never starts the configured pull.
			// Legacy subscribers must still be able to recover.
			play.PlayNotifications, err = billing.NewPlayPull(billing.PlayPullConfig{
				Package: "dev.mychef.app", Project: "fixture-project", Subscription: "fixture-play-rtdn",
				AccessToken: func(context.Context) (string, error) { return "", billing.ErrStoreUnavailable },
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			configured[billing.Play] = play
			apple := configured[billing.Apple]
			apple.ReconcileApple = true
			configured[billing.Apple] = apple
			// A new process opens the same file with a new in-memory lifecycle.
			// A second subscriber on the old handle deliberately shares its generation.
			if err := lifecycle.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := a.Store.OpenLifecycleJournal(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			lifecycle = reopened
			install := func() http.Handler {
				t.Helper()
				subscription, err := NewPublicSubscriberBilling(ctx, a.Store, lifecycle, configured)
				if err != nil {
					t.Fatal(err)
				}
				if worker, err := subscription.PrepareAppleReconciliation(ctx, nil); worker != nil || err == nil ||
					subscription.appleNotifications != nil {
					t.Fatal("an unsupported callback binding remained enabled")
				}
				a.Config.PublicSubscriberBilling = subscription
				edge, assertion := publicReviewerEdgeFixture(t)
				token := assertion(nil)
				handler := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Fixture-Edge") == "1" {
						r.Header.Set("Cf-Access-Jwt-Assertion", token)
						r.Header.Set(publicReviewerClientIPHeader, "192.0.2.21")
					}
					handler.ServeHTTP(w, r)
				})
			}
			entry := install()
			request := func(h http.Handler, suffix, email string, trusted bool, expected int) string {
				t.Helper()
				payload := map[string]string{"email": email, "password": password}
				if suffix == "subscription/restore" {
					payload["store"], payload["reference"] = string(platform), reference
				}
				raw, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, nativeAppPrefix+suffix, strings.NewReader(string(raw)))
				r.Host = "mychef.dev"
				r.TLS = &tls.ConnectionState{}
				r.Header.Set("Content-Type", "application/json")
				if trusted {
					r.Header.Set("X-Fixture-Edge", "1")
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != expected || len(w.Result().Cookies()) != 0 {
					t.Fatalf("%s returned %d (want %d) or issued a cookie", suffix, w.Code, expected)
				}
				return w.Body.String()
			}
			for _, denied := range []string{"login", "refresh", "billing/checkout", "billing/reserve"} {
				request(entry, denied, owner.Email, true, http.StatusNotFound)
			}
			request(private, "subscription/status", owner.Email, true, http.StatusNotFound)
			request(entry, "subscription/status", owner.Email, false, http.StatusNotFound)
			request(entry, "subscription/status", other.Email, true, http.StatusNotFound)
			if response := request(entry, "subscription/status", owner.Email, true, http.StatusOK); !strings.Contains(response, "pending_verification") || strings.Contains(response, "paidThrough") {
				t.Fatal("restart exposed a funded period before provider re-verification")
			}
			request(entry, "subscription/restore", other.Email, true, http.StatusNotFound)
			if platform == billing.Play {
				if _, err := inspect.ExecContext(ctx, `CREATE TRIGGER fixture_fail_public_poll BEFORE INSERT ON billing_play_polls
 BEGIN SELECT RAISE(ABORT,'fixture polling write failed'); END`); err != nil {
					t.Fatal(err)
				}
				response := request(entry, "subscription/restore", owner.Email, true, http.StatusServiceUnavailable)
				if strings.Contains(response, "completeStoreTransaction") {
					t.Fatal("failed polling write authorized Play completion")
				}
				if status, err := a.Config.PublicSubscriberBilling.journal.SubscriberOverview(ctx, incarnation, billing.Production, now); err != nil || status.Subscription != nil {
					t.Fatalf("failed polling write left a funded entitlement: %v", err)
				}
				if _, err := inspect.ExecContext(ctx, "DROP TRIGGER fixture_fail_public_poll"); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				response := request(entry, "subscription/restore", owner.Email, true, http.StatusOK)
				if !strings.Contains(response, "paidThrough") || !strings.Contains(response, `"completeStoreTransaction":true`) ||
					strings.Contains(response, period.Transaction) || strings.Contains(response, attempt.Binding) || strings.Contains(response, "token") {
					t.Fatal("restore omitted the funded period or exposed purchase or session authority")
				}
			}
			if platform == billing.Play {
				var encrypted []byte
				if err := inspect.QueryRowContext(ctx, `SELECT ciphertext FROM billing_play_polls
 WHERE environment='production' AND binding=? AND token_digest=?`, attempt.Binding, period.Subscription).Scan(&encrypted); err != nil ||
					len(encrypted) <= len(reference) || bytes.Contains(encrypted, []byte(reference)) {
					t.Fatalf("Play restore did not retain an encrypted polling reference: %v", err)
				}
				wrong := play
				wrong.InboxKey = sha256.Sum256([]byte("wrong disposable Play scope key"))
				configured[billing.Play] = wrong
				wrongEntry := install()
				response := request(wrongEntry, "subscription/restore", owner.Email, true, http.StatusNotFound)
				if strings.Contains(response, "completeStoreTransaction") {
					t.Fatal("wrong key allowed Play completion")
				}
				configured[billing.Play] = play
				entry = install()
				if response := request(entry, "subscription/restore", owner.Email, true, http.StatusOK); !strings.Contains(response, `"completeStoreTransaction":true`) {
					t.Fatal("new runtime could not reuse the encrypted polling reference")
				}
			}
			otherAccount, err := a.Store.AccountProfile(ctx, other)
			if err != nil {
				t.Fatal(err)
			}
			pending, err := a.Config.PublicSubscriberBilling.journal.Reserve(ctx, otherAccount.AccountInstance, billing.Production, platform, billing.Annual, now)
			if err != nil {
				t.Fatal(err)
			}
			request(entry, "subscription/status", other.Email, true, http.StatusNotFound)
			if err := a.Config.PublicSubscriberBilling.journal.Launch(ctx, pending, now); err != nil {
				t.Fatal(err)
			}
			if response := request(entry, "subscription/status", other.Email, true, http.StatusOK); !strings.Contains(response, "pending_verification") || strings.Contains(response, pending.ID) {
				t.Fatal("launched purchase status was hidden or exposed checkout authority")
			}

			// A provider response that arrives after account authority changes
			// must leave the currently recorded paid period intact.
			selected := a.Config.PublicSubscriberBilling.sellers[platform]
			provider := selected.Provider.(*publicSubscriberProof)
			provider.proof.Period.Revoked = true
			provider.proof.Period.ObservedAt = period.ObservedAt.Add(time.Minute)
			provider.beforeLookup = func() error {
				return a.Store.DB.WithContext(ctx).Model(&store.User{}).Where("user_id=?", owner.ID).Update("password", "changed-fixture-credential").Error
			}
			request(entry, "subscription/restore", owner.Email, true, http.StatusNotFound)
			retained, err := a.Config.PublicSubscriberBilling.journal.SubscriberOverview(ctx, incarnation, billing.Production, now)
			if err != nil || retained.Subscription == nil || !retained.Subscription.PaidThrough.Equal(period.PaidThrough) {
				t.Fatalf("restore wrote the later provider result after reauthentication authority changed: %v", err)
			}
			// The same verified provider result takes effect once the
			// request proves the current account and no change is in flight.
			if err := a.Store.DB.WithContext(ctx).Model(&store.User{}).Where("user_id=?", owner.ID).Update("password", owner.Password).Error; err != nil {
				t.Fatal(err)
			}
			provider.beforeLookup = nil
			response := request(entry, "subscription/restore", owner.Email, true, http.StatusOK)
			var revoked publicSubscriberStatusResponse
			if err := json.Unmarshal([]byte(response), &revoked); err != nil || !revoked.CompleteStoreTransaction ||
				revoked.Subscription != nil || revoked.Management == nil || revoked.Management.State != "revoked" {
				t.Fatal("a committed revocation must acknowledge completion without claiming active Premium")
			}
			if platform == billing.Apple {
				j := a.Config.PublicSubscriberBilling.journal
				play, err := j.Reserve(ctx, incarnation, billing.Production, billing.Play, billing.Monthly, now)
				if err != nil {
					t.Fatal(err)
				}
				if err := j.Launch(ctx, play, now); err != nil {
					t.Fatal(err)
				}
				if err := j.Fulfil(ctx, billing.VerifiedPeriod{
					Store: billing.Play, Environment: billing.Production, Binding: play.Binding, Subscription: "synthetic-play-lineage",
					Transaction: "synthetic-play-period", Interval: billing.Monthly, StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				response = request(entry, "subscription/restore", owner.Email, true, http.StatusOK)
				var existingPlay publicSubscriberStatusResponse
				if err := json.Unmarshal([]byte(response), &existingPlay); err != nil || !existingPlay.CompleteStoreTransaction ||
					existingPlay.Subscription == nil || existingPlay.Subscription.Store != billing.Play {
					t.Fatal("an accepted old Apple transaction must remain distinguishable from active Play Premium")
				}
			}
			var count int
			if err := a.Store.SQL.QueryRow("SELECT (SELECT count(*) FROM sessions)+(SELECT count(*) FROM native_families)").Scan(&count); err != nil || count != 0 {
				t.Fatalf("subscriber exchange issued an app session: count=%d err=%v", count, err)
			}
		})
	}
}
