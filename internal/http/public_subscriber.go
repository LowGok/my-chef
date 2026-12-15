package httpapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

const (
	publicSubscriberStatus  = nativeAppPrefix + "subscription/status"
	publicSubscriberRestore = nativeAppPrefix + "subscription/restore"
)

type PublicSubscriberStore struct {
	Offers   []billing.Offer
	Provider billing.RestoreProvider
}

// PublicSubscriberBilling exposes status and provider-verified recovery only.
// Startup must supply the public store bindings and its locked app/journal pair.
type PublicSubscriberBilling struct {
	primary   *store.Store
	lifecycle *store.LifecycleJournal
	journal   *billing.Journal
	sellers   map[billing.Store]PublicSubscriberStore
}

type publicSubscriberStatusResponse struct {
	billing.SubscriberOverview
	CompleteStoreTransaction bool `json:"completeStoreTransaction,omitempty"`
}

func NewPublicSubscriberBilling(ctx context.Context, primary *store.Store, lifecycle *store.LifecycleJournal, sellers map[billing.Store]PublicSubscriberStore) (*PublicSubscriberBilling, error) {
	bindings := make(map[billing.Store]PublicSubscriberStore, 2)
	if len(sellers) != 2 {
		return nil, billing.ErrPurchaseBinding
	}
	for _, platform := range []billing.Store{billing.Apple, billing.Play} {
		selected := sellers[platform]
		if selected.Provider == nil || len(selected.Offers) != 2 {
			return nil, billing.ErrPurchaseBinding
		}
		intervals := make(map[billing.Interval]bool, 2)
		for _, offer := range selected.Offers {
			if offer.Store != platform || offer.Environment != billing.Production || offer.App != "dev.mychef.app" ||
				offer.Product == "" || platform == billing.Apple && offer.BasePlan != "" ||
				platform == billing.Play && offer.BasePlan == "" {
				return nil, billing.ErrPurchaseBinding
			}
			intervals[offer.Interval] = true
		}
		if !intervals[billing.Monthly] || !intervals[billing.Annual] {
			return nil, billing.ErrPurchaseBinding
		}
		selected.Offers = slices.Clone(selected.Offers)
		bindings[platform] = selected
	}
	runtime, err := lifecycle.StartPremiumRuntime(ctx, primary)
	if err != nil {
		return nil, err
	}
	return &PublicSubscriberBilling{primary: primary, lifecycle: lifecycle, journal: runtime, sellers: bindings}, nil
}

func (a *API) publicSubscriber(w http.ResponseWriter, r *http.Request, reviewers *publicReviewerSessions, access *publicReviewerAccess) bool {
	path := r.URL.EscapedPath()
	if path != publicSubscriberStatus && path != publicSubscriberRestore {
		return false
	}
	cfg := a.Config.PublicSubscriberBilling
	if cfg == nil || cfg.primary != a.Store || r.Method != http.MethodPost || r.URL.RawQuery != "" ||
		len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("Cookie")) != 0 {
		http.NotFound(w, r)
		return true
	}
	client := access.clientAddress(r)
	policy, _ := reviewers.snapshot()
	if !client.IsValid() || policy.active(time.Now()) {
		http.NotFound(w, r)
		return true
	}
	if a.throttle(w, r, "subscriber:"+client.String(), 15) {
		a.recoverSubscriber(w, r, reviewers, cfg, path == publicSubscriberRestore)
	}
	return true
}

func (a *API) recoverSubscriber(w http.ResponseWriter, r *http.Request, reviewers *publicReviewerSessions, cfg *PublicSubscriberBilling, restore bool) {
	ctx := r.Context()
	var input struct {
		Email     string        `json:"email"`
		Password  string        `json:"password"`
		Store     billing.Store `json:"store"`
		Reference string        `json:"reference"`
	}
	if !a.decodeCredentials(w, r, &input) {
		return
	}
	seller := cfg.sellers[input.Store]
	if restore && (seller.Provider == nil || input.Reference == "" || len(input.Reference) > 16<<10) ||
		!restore && (input.Store != "" || input.Reference != "") {
		a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the subscription request.")
		return
	}
	target, err := a.Auth.ResolveLogin(ctx, input.Email)
	if err != nil {
		a.subscriberError(w, r, err)
		return
	}
	if !a.throttle(w, r, "subscriber:"+target.RateLimitKey(), 10) {
		return
	}
	account, err := a.Auth.VerifySubscriber(ctx, target, input.Password)
	if err != nil {
		a.subscriberError(w, r, err)
		return
	}
	withAccount := func(next func() error) error {
		reviewers.mu.RLock()
		defer reviewers.mu.RUnlock()
		if reviewers.policy.active(time.Now()) {
			return auth.ErrCredentials
		}
		return a.Auth.WithSubscriberAccount(ctx, account, func() error {
			if err := cfg.lifecycle.CheckReady(ctx); err != nil {
				return err
			}
			return next()
		})
	}
	var response publicSubscriberStatusResponse
	if restore {
		result, err := cfg.journal.RestoreWithFence(ctx, account.Incarnation(), input.Store, billing.Production,
			seller.Offers, input.Reference, seller.Provider, withAccount)
		if err != nil {
			a.subscriberError(w, r, err)
			return
		}
		response.CompleteStoreTransaction = result.CompleteStoreTransaction
	}
	err = withAccount(func() error {
		var err error
		response.SubscriberOverview, err = cfg.journal.SubscriberOverview(ctx, account.Incarnation(), billing.Production, time.Now())
		return err
	})
	if err != nil {
		a.subscriberError(w, r, err)
		return
	}
	if !response.Pending && response.Subscription == nil && response.Management == nil {
		http.NotFound(w, r)
		return
	}
	a.write(w, http.StatusOK, response)
}

func (a *API) subscriberError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, auth.ErrCredentials) || errors.Is(err, billing.ErrPurchaseBinding) {
		http.NotFound(w, r)
		return
	}
	a.fail(w, r, http.StatusServiceUnavailable, "subscription_unavailable", "Subscription status is temporarily unavailable.")
}
