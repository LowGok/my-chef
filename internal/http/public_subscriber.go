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
	publicAppleNotification = nativeAppPrefix + "subscription/apple/notifications"
)

// PublicAppleCheckoutBinding is the protected, exact-build configuration.
type PublicAppleCheckoutBinding struct {
	AppID, AttestedVersion, Group string
	Revision                      int64
	Scope                         [32]byte
}

type PublicSubscriberStore struct {
	Offers            []billing.Offer
	Provider          billing.RestoreProvider
	InboxKey          [32]byte
	ReconcileApple    bool
	PlayNotifications *billing.PlayPull
	PlayCheckout      *PublicPlayCheckout
	AppleCheckout     *PublicAppleCheckoutBinding
}

// PublicSubscriberBilling owns subscription recovery and approved checkout preparation.
// Startup must supply the public store bindings and its locked app/journal pair.
type PublicSubscriberBilling struct {
	primary            *store.Store
	lifecycle          *store.LifecycleJournal
	journal            *billing.Journal
	play               *billing.PlayInbox
	playService        *billing.PlayService
	sellers            map[billing.Store]PublicSubscriberStore
	appleNotifications http.Handler
	appleCheckout      *billing.PublicAppleCheckout
	appleCallbackErr   error
	appleCallbackLimit requestLimits
}

type publicSubscriberStatusResponse struct {
	billing.SubscriberOverview
	CompleteStoreTransaction  bool `json:"completeStoreTransaction,omitempty"`
	ServerCompletionScheduled bool `json:"serverCompletionScheduled,omitempty"`
}

func NewPublicSubscriberBilling(ctx context.Context, primary *store.Store, lifecycle *store.LifecycleJournal, sellers map[billing.Store]PublicSubscriberStore) (*PublicSubscriberBilling, error) {
	bindings := make(map[billing.Store]PublicSubscriberStore, 2)
	var playKey [32]byte
	defer clear(playKey[:])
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
		if platform == billing.Play {
			if selected.InboxKey == ([32]byte{}) || selected.ReconcileApple || selected.AppleCheckout != nil {
				return nil, billing.ErrPurchaseBinding
			}
			if selected.PlayCheckout != nil {
				binding := *selected.PlayCheckout
				if binding.Integrity == nil || binding.Revision <= 0 || binding.CloudProjectNumber < 0 {
					return nil, billing.ErrPurchaseBinding
				}
				if binding.StatusCache != nil {
					if binding.CloudProjectNumber <= 0 || binding.AttestationStatus != nil {
						return nil, billing.ErrPurchaseBinding
					}
					binding.AttestationStatus = binding.StatusCache.Current
				}
				if binding.AttestationStatus != nil {
					var err error
					binding.installation, err = billing.NewAndroidKeyAttestationVerifier(binding.Integrity)
					if err != nil {
						return nil, err
					}
				}
				selected.PlayCheckout = &binding
			}
			playKey = selected.InboxKey
			clear(selected.InboxKey[:])
		} else {
			if selected.InboxKey != ([32]byte{}) || selected.PlayNotifications != nil || selected.PlayCheckout != nil {
				return nil, billing.ErrPurchaseBinding
			}
			if apple := selected.AppleCheckout; apple != nil {
				if !publicAppleGroupID.MatchString(apple.Group) {
					return nil, billing.ErrPurchaseBinding
				}
				if err := billing.ValidatePublicAppleCheckoutBinding(apple.AppID, apple.AttestedVersion, apple.Revision, apple.Scope); err != nil {
					return nil, err
				}
				binding := *apple
				selected.AppleCheckout = &binding
			}
		}
		selected.Offers = slices.Clone(selected.Offers)
		bindings[platform] = selected
	}
	runtime, err := lifecycle.StartPremiumRuntime(ctx, primary)
	if err != nil {
		return nil, err
	}
	playSeller := bindings[billing.Play]
	play, err := billing.NewPublicPlayInbox(ctx, runtime, playSeller.Offers, playSeller.Provider, playKey)
	if err != nil {
		return nil, err
	}
	binding := &PublicSubscriberBilling{primary: primary, lifecycle: lifecycle, journal: runtime, play: play, sellers: bindings}
	apple := bindings[billing.Apple]
	if selected := apple.AppleCheckout; selected != nil {
		binding.appleCheckout, err = billing.NewPublicAppleCheckout(runtime, selected.AppID, selected.AttestedVersion,
			selected.Revision, selected.Scope)
		if err != nil {
			return nil, err
		}
	}
	if apple.ReconcileApple {
		provider, ok := apple.Provider.(*billing.AppleProvider)
		if ok {
			binding.appleNotifications, binding.appleCallbackErr = provider.PublicNotificationHandler(ctx, runtime)
		} else {
			binding.appleCallbackErr = billing.ErrStoreUnavailable
		}
	}
	return binding, nil
}

// Entitlements reads paid app access from the same protected production
// journal used for purchase, restore and renewal reconciliation.
func (b *PublicSubscriberBilling) Entitlements() store.PersonalEntitlementReader {
	return store.NativeBillingEntitlementReader(b.journal, billing.Production, nil, nil)
}

// PrepareAppleReconciliation is inert unless the approved production settings
// explicitly select discovery, renewal polling and completion.
func (b *PublicSubscriberBilling) PrepareAppleReconciliation(ctx context.Context, report func(billing.AppleWorkerHealth)) (*billing.AppleWorker, error) {
	if b == nil || !b.sellers[billing.Apple].ReconcileApple {
		return nil, nil
	}
	if b.appleCallbackErr != nil {
		return nil, b.appleCallbackErr
	}
	seller := b.sellers[billing.Apple]
	provider, ok := seller.Provider.(*billing.AppleProvider)
	if !ok {
		return nil, billing.ErrStoreUnavailable
	}
	return billing.NewPublicAppleWorker(ctx, provider, b.journal, seller.Offers, b.withLiveOwner, b.lifecycle.BeginPremiumAccount, b.admitReconciliation, report)
}

// PreparePlayReconciliation is called during startup before either public
// listener can serve recovery. Only a configured pull binds server completion.
func (b *PublicSubscriberBilling) PreparePlayReconciliation(ctx context.Context, report func(billing.PlayWorkerHealth)) (*billing.PlayService, error) {
	if b == nil || b.sellers[billing.Play].PlayNotifications == nil {
		return nil, nil
	}
	service, err := billing.NewPublicPlayService(ctx, b.sellers[billing.Play].PlayNotifications, b.play,
		b.withLiveOwner, b.lifecycle.BeginPremiumAccount, b.admitReconciliation, report)
	if err != nil {
		return nil, err
	}
	b.playService = service
	return service, nil
}

func (b *PublicSubscriberBilling) withLiveOwner(ctx context.Context, owner string, apply func() error) error {
	release, err := b.lifecycle.BeginPremiumAccount(ctx, owner)
	if err != nil {
		return err
	}
	defer release()
	return apply()
}

func (b *PublicSubscriberBilling) admitReconciliation(ctx context.Context) (func(), error) {
	if err := b.lifecycle.CheckReady(ctx); err != nil {
		return nil, err
	}
	return func() {}, nil
}

func (a *API) publicSubscriber(w http.ResponseWriter, r *http.Request, reviewers *publicReviewerSessions, access *publicReviewerAccess) bool {
	path := r.URL.EscapedPath()
	if path != publicSubscriberStatus && path != publicSubscriberRestore && path != publicAppleNotification {
		return false
	}
	cfg := a.Config.PublicSubscriberBilling
	if cfg == nil || cfg.primary != a.Store || r.Method != http.MethodPost || r.URL.RawQuery != "" ||
		len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("Cookie")) != 0 {
		http.NotFound(w, r)
		return true
	}
	client := access.clientAddress(r)
	if !client.IsValid() {
		http.NotFound(w, r)
		return true
	}
	if path == publicAppleNotification {
		if cfg.appleNotifications == nil {
			http.NotFound(w, r)
			return true
		}
		if !cfg.appleCallbackLimit.allowed(client.String(), 60) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		if err := cfg.lifecycle.CheckReady(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		cfg.appleNotifications.ServeHTTP(w, r)
		return true
	}
	policy, _ := reviewers.snapshot()
	if policy.active(time.Now()) {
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
		var result billing.CheckoutResult
		if input.Store == billing.Play && cfg.playService != nil {
			result, err = cfg.playService.Restore(ctx, account.Incarnation(), input.Reference, withAccount)
		} else if input.Store == billing.Play && seller.PlayNotifications != nil {
			proof := billing.WithProviderSubmission(ctx, func(ctx context.Context) (func(), error) {
				return cfg.lifecycle.BeginPremiumAccount(ctx, account.Incarnation())
			})
			result, err = cfg.play.RestoreWithPublicWorkerUnavailable(proof, account.Incarnation(), input.Reference, withAccount)
		} else if input.Store == billing.Play {
			result, err = cfg.play.Restore(ctx, account.Incarnation(), input.Reference, withAccount)
		} else {
			result, err = cfg.journal.RestoreWithFence(ctx, account.Incarnation(), input.Store, billing.Production,
				seller.Offers, input.Reference, seller.Provider, withAccount)
		}
		if err != nil {
			a.subscriberError(w, r, err)
			return
		}
		response.CompleteStoreTransaction = result.CompleteStoreTransaction
		response.ServerCompletionScheduled = result.ServerCompletionScheduled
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
