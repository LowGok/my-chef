package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

const (
	publicPlayPrepareSuffix = "billing/play/prepare"
	publicPlayOffersSuffix  = "billing/play/offers"
)

// PublicPlayCheckout supplies the pinned Play build verifier and the approved
// durable checkout revision. Configuration cannot turn on the journal gate.
type PublicPlayCheckout struct {
	Integrity          *billing.PlayIntegrityVerifier
	Revision           int64
	CloudProjectNumber int64
	StatusCache        *billing.AndroidAttestationCache
	// AttestationStatus returns the current immutable public revocation snapshot
	// from local custody. It must not perform network I/O in a request handler.
	AttestationStatus func() *billing.AndroidAttestationStatus
	installation      *billing.AndroidKeyAttestationVerifier
}

func (a *API) readPublicPlayOffers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cfg := a.Config.PublicSubscriberBilling
	if !info(r).Native || info(r).NativeLane != store.PublicNativeLane ||
		cfg == nil || cfg.primary != a.Store || len(r.Header.Values("Origin")) != 0 ||
		len(r.Header.Values("Cookie")) != 0 || r.ContentLength != 0 {
		http.NotFound(w, r)
		return
	}
	checkout := cfg.sellers[billing.Play].PlayCheckout
	if checkout == nil {
		http.NotFound(w, r)
		return
	}
	if !a.throttle(w, r, "play-offers:"+address(r), 30) {
		return
	}
	ctx := r.Context()
	var offers []billing.PublicPlayOfferTerms
	var owner int64
	err := a.Auth.WithPublicNativePurchaseSession(ctx, nativeBearer(r), "android", func(session auth.NativePurchaseSession) error {
		if err := cfg.lifecycle.CheckReady(ctx); err != nil {
			return err
		}
		if checkout.AttestationStatus == nil || checkout.AttestationStatus() == nil {
			return billing.ErrStoreUnavailable
		}
		var err error
		owner = session.UserID
		offers, err = cfg.journal.PublicPlayOffers(ctx, session.Owner, checkout.Revision, checkout.Integrity, time.Now())
		return err
	})
	switch {
	case err == nil:
		w.Header().Set("X-MyChef-User", strconv.FormatInt(owner, 10))
		a.write(w, http.StatusOK, struct {
			Currency string                         `json:"currency"`
			Offers   []billing.PublicPlayOfferTerms `json:"offers"`
		}{Currency: "EUR", Offers: offers})
	case errors.Is(err, auth.ErrSession), errors.Is(err, auth.ErrNativeIdentityPolicy):
		a.err(w, r, err)
	case errors.Is(err, billing.ErrUnresolved):
		http.NotFound(w, r)
	default:
		a.subscriberError(w, r, err)
	}
}

func (a *API) preparePublicPlayCheckout(w http.ResponseWriter, r *http.Request) {
	cfg := a.Config.PublicSubscriberBilling
	if !info(r).Native || info(r).NativeLane != store.PublicNativeLane ||
		cfg == nil || cfg.primary != a.Store || len(r.Header.Values("Origin")) != 0 ||
		len(r.Header.Values("Cookie")) != 0 {
		http.NotFound(w, r)
		return
	}
	play := cfg.sellers[billing.Play]
	if play.PlayCheckout == nil {
		http.NotFound(w, r)
		return
	}
	if !a.throttle(w, r, "play-prepare:"+address(r), 20) {
		return
	}
	var body struct {
		Interval billing.Interval `json:"interval"`
	}
	if !a.decodeCredentials(w, r, &body) {
		return
	}
	var offer billing.Offer
	for _, candidate := range play.Offers {
		if candidate.Interval == body.Interval {
			offer = candidate
			break
		}
	}
	if offer.Store != billing.Play {
		a.fail(w, r, http.StatusBadRequest, "invalid_interval", "Choose a subscription interval.")
		return
	}
	ctx := r.Context()
	var prepared billing.PublicPlayPreparation
	err := a.Auth.WithPublicNativePurchaseSession(ctx, nativeBearer(r), "android", func(session auth.NativePurchaseSession) error {
		if err := cfg.lifecycle.CheckReady(ctx); err != nil {
			return err
		}
		if play.PlayCheckout.AttestationStatus == nil || play.PlayCheckout.AttestationStatus() == nil {
			return billing.ErrStoreUnavailable
		}
		var err error
		prepared, err = cfg.journal.PreparePublicPlayCheckout(ctx, session.Owner, session.Family, session.AccessDigest,
			offer, play.PlayCheckout.Revision, play.PlayCheckout.Integrity, time.Now())
		return err
	})
	switch {
	case err == nil:
		if play.PlayCheckout.CloudProjectNumber > 0 {
			prepared.CloudProjectNumber = strconv.FormatInt(play.PlayCheckout.CloudProjectNumber, 10)
		}
		a.write(w, http.StatusOK, prepared)
	case errors.Is(err, auth.ErrSession), errors.Is(err, auth.ErrNativeIdentityPolicy):
		a.err(w, r, err)
	case errors.Is(err, billing.ErrCheckoutBusy), errors.Is(err, billing.ErrAlreadyPremium):
		a.fail(w, r, http.StatusConflict, "checkout_unavailable", "A subscription or purchase already exists.")
	case errors.Is(err, billing.ErrUnresolved):
		http.NotFound(w, r)
	default:
		a.subscriberError(w, r, err)
	}
}
