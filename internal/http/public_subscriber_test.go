package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
			const password = "Disposable subscriber 2026!"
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
				configured[seller] = PublicSubscriberStore{Offers: offers, Provider: publicSubscriberProof{
					proof: billing.ProviderProof{App: offer.App, Product: offer.Product, BasePlan: offer.BasePlan, Region: "fixture-region", Period: period},
				}}
			}
			install := func() http.Handler {
				t.Helper()
				subscription, err := NewPublicSubscriberBilling(ctx, a.Store, lifecycle, configured)
				if err != nil {
					t.Fatal(err)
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
					payload["store"], payload["reference"] = string(platform), "synthetic-provider-reference"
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
			for range 2 {
				response := request(entry, "subscription/restore", owner.Email, true, http.StatusOK)
				if !strings.Contains(response, "paidThrough") || !strings.Contains(response, `"completeStoreTransaction":true`) ||
					strings.Contains(response, period.Transaction) || strings.Contains(response, attempt.Binding) || strings.Contains(response, "token") {
					t.Fatal("restore omitted the funded period or exposed purchase or session authority")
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
			provider := selected.Provider.(publicSubscriberProof)
			provider.proof.Period.Revoked = true
			provider.proof.Period.ObservedAt = period.ObservedAt.Add(time.Minute)
			provider.beforeLookup = func() error {
				return a.Store.DB.WithContext(ctx).Model(&store.User{}).Where("user_id=?", owner.ID).Update("password", "changed-fixture-credential").Error
			}
			selected.Provider = provider
			a.Config.PublicSubscriberBilling.sellers[platform] = selected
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
			selected.Provider = provider
			a.Config.PublicSubscriberBilling.sellers[platform] = selected
			if response := request(entry, "subscription/restore", owner.Email, true, http.StatusOK); !strings.Contains(response, `"state":"revoked"`) || strings.Contains(response, "paidThrough") {
				t.Fatal("current credentials did not apply the same verified revocation")
			}
			var count int
			if err := a.Store.SQL.QueryRow("SELECT (SELECT count(*) FROM sessions)+(SELECT count(*) FROM native_families)").Scan(&count); err != nil || count != 0 {
				t.Fatalf("subscriber exchange issued an app session: count=%d err=%v", count, err)
			}
		})
	}
}
