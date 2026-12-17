package httpapi

import (
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

const (
	publicAppleContextSuffix          = "billing/apple/installation/context"
	publicAppleChallengeSuffix        = "billing/apple/installation/challenge"
	publicAppleEnrollSuffix           = "billing/apple/installation/enroll"
	publicAppleOffersSuffix           = "billing/apple/offers"
	publicApplePrepareSuffix          = "billing/apple/prepare"
	publicAppleLaunchSuffix           = "billing/apple/launch"
	publicAppleRefusalChallengeSuffix = "billing/apple/refusal/challenge"
	publicAppleRefusalSuffix          = "billing/apple/refusal"
)

var publicAppleGroupID = regexp.MustCompile(`^[0-9]{1,32}$`)

func (a *API) publicAppleOperation(operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := a.Config.PublicSubscriberBilling
		if !info(r).Native || info(r).NativeLane != store.PublicNativeLane ||
			cfg == nil || cfg.primary != a.Store || cfg.appleCheckout == nil ||
			r.URL.ForceQuery || r.URL.RawQuery != "" ||
			len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Cookie")) != 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if !a.throttle(w, r, "apple-checkout:"+address(r), 30) {
			return
		}

		ctx := r.Context()
		bearer := nativeBearer(r)
		checkout := cfg.appleCheckout
		var owner int64
		withSession := func(operation func(billing.PublicAppleActor) error) error {
			return a.Auth.WithPublicNativePurchaseSession(ctx, bearer, "ios", func(live auth.NativePurchaseSession) error {
				if err := cfg.lifecycle.CheckReady(ctx); err != nil {
					return err
				}
				owner = live.UserID
				return operation(billing.PublicAppleActor{Owner: live.Owner, Family: live.Family, Access: live.AccessDigest})
			})
		}
		var expected billing.PublicAppleActor
		confirmSession := func(commit func() error) error {
			return withSession(func(live billing.PublicAppleActor) error {
				if expected != live {
					return auth.ErrSession
				}
				return commit()
			})
		}
		loadSession := func() error {
			return withSession(func(live billing.PublicAppleActor) error {
				expected = live
				return nil
			})
		}

		var response any
		var err error
		switch operation {
		case publicAppleOffersSuffix:
			if r.ContentLength != 0 {
				http.NotFound(w, r)
				return
			}
			apple := cfg.sellers[billing.Apple]
			err = withSession(func(live billing.PublicAppleActor) error {
				offers, err := checkout.Offers(ctx, live, apple.Offers, time.Now())
				if err != nil {
					return err
				}
				response = struct {
					Group      string                     `json:"group"`
					Currency   string                     `json:"currency"`
					Storefront string                     `json:"storefront"`
					Offers     []billing.PublicAppleOffer `json:"offers"`
				}{apple.AppleCheckout.Group, "EUR", "BEL", offers}
				return nil
			})
		case publicAppleContextSuffix, publicAppleChallengeSuffix:
			var body *struct{}
			if !a.decodeCredentialsLimit(w, r, &body, 1024) {
				return
			}
			if body == nil {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Send a JSON request object.")
				return
			}
			err = withSession(func(live billing.PublicAppleActor) error {
				installation, err := checkout.EnrollmentContext(ctx, live)
				if err != nil || operation == publicAppleContextSuffix {
					response = installation
					return err
				}
				var challenge [32]byte
				challenge, err = checkout.BeginEnrollment(ctx, live, time.Now())
				response = struct {
					Slot      string `json:"slot"`
					Challenge string `json:"challenge"`
				}{Slot: installation.Slot, Challenge: base64.RawURLEncoding.EncodeToString(challenge[:])}
				return err
			})
		case publicAppleEnrollSuffix:
			var body struct {
				Challenge string `json:"challenge"`
				KeyID     string `json:"keyId"`
				Proof     string `json:"proof"`
			}
			if !a.decodeCredentialsLimit(w, r, &body, 90<<10) {
				return
			}
			challenge, challengeOK := decodePlayInstallationDigest(body.Challenge)
			key, keyOK := decodePlayInstallationDigest(body.KeyID)
			proof, proofOK := decodePublicAppleProof(body.Proof, 64<<10)
			if !challengeOK || !keyOK || !proofOK {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the installation proof encoding and size.")
				return
			}
			err = loadSession()
			if err == nil {
				err = checkout.Enroll(ctx, expected, challenge, key, proof, confirmSession, time.Now)
			}
		case publicApplePrepareSuffix:
			var body struct {
				Interval billing.Interval `json:"interval"`
				Product  string           `json:"product"`
				Group    string           `json:"group"`
			}
			if !a.decodeCredentialsLimit(w, r, &body, 1024) {
				return
			}
			apple := cfg.sellers[billing.Apple]
			var offer billing.Offer
			for _, candidate := range apple.Offers {
				if candidate.Interval == body.Interval {
					offer = candidate
					break
				}
			}
			if offer.Store != billing.Apple {
				a.fail(w, r, http.StatusBadRequest, "invalid_interval", "Choose a subscription interval.")
				return
			}
			err = withSession(func(live billing.PublicAppleActor) error {
				if body.Product != offer.Product || body.Group != apple.AppleCheckout.Group {
					return billing.ErrUnresolved
				}
				prepared, err := checkout.Prepare(ctx, live, offer, time.Now())
				if err != nil {
					return err
				}
				response = struct {
					billing.PublicApplePreparation
					Group string `json:"group"`
				}{PublicApplePreparation: prepared, Group: apple.AppleCheckout.Group}
				return nil
			})
		case publicAppleLaunchSuffix:
			var body struct {
				AttemptID string `json:"attemptId"`
				Challenge string `json:"challenge"`
				Proof     string `json:"proof"`
			}
			if !a.decodeCredentialsLimit(w, r, &body, 4096) {
				return
			}
			challenge, challengeOK := decodePlayInstallationDigest(body.Challenge)
			proof, proofOK := decodePublicAppleProof(body.Proof, 1024)
			if !challengeOK || !proofOK {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the launch proof encoding and size.")
				return
			}
			err = loadSession()
			if err == nil {
				response, err = checkout.Authorize(ctx, expected, body.AttemptID, challenge, proof, confirmSession, time.Now)
			}
		case publicAppleRefusalChallengeSuffix:
			var body struct {
				AttemptID string `json:"attemptId"`
				Permit    string `json:"permit"`
			}
			if !a.decodeCredentialsLimit(w, r, &body, 1024) {
				return
			}
			permit, ok := decodePlayInstallationDigest(body.Permit)
			if !ok {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the refusal permit encoding.")
				return
			}
			err = withSession(func(live billing.PublicAppleActor) error {
				var err error
				response, err = checkout.IssueRefusalChallenge(ctx, live, body.AttemptID, permit, time.Now())
				return err
			})
		case publicAppleRefusalSuffix:
			var body struct {
				AttemptID string `json:"attemptId"`
				Permit    string `json:"permit"`
				Challenge string `json:"challenge"`
				Proof     string `json:"proof"`
			}
			if !a.decodeCredentialsLimit(w, r, &body, 4096) {
				return
			}
			permit, permitOK := decodePlayInstallationDigest(body.Permit)
			challenge, challengeOK := decodePlayInstallationDigest(body.Challenge)
			proof, proofOK := decodePublicAppleProof(body.Proof, 1024)
			if !permitOK || !challengeOK || !proofOK {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the refusal proof encoding and size.")
				return
			}
			err = loadSession()
			if err == nil {
				err = checkout.CompleteRefusal(ctx, expected, body.AttemptID, permit, challenge, proof, confirmSession, time.Now)
			}
		default:
			http.NotFound(w, r)
			return
		}
		switch {
		case errors.Is(err, auth.ErrSession), errors.Is(err, auth.ErrNativeIdentityPolicy):
			a.err(w, r, err)
		case errors.Is(err, billing.ErrCheckoutBusy), errors.Is(err, billing.ErrAlreadyPremium):
			a.fail(w, r, http.StatusConflict, "checkout_unavailable", "A subscription or purchase already exists.")
		case errors.Is(err, billing.ErrUnresolved):
			http.NotFound(w, r)
		case err != nil:
			a.subscriberError(w, r, err)
		default:
			w.Header().Set("X-MyChef-User", strconv.FormatInt(owner, 10))
			if response == nil {
				w.WriteHeader(http.StatusNoContent)
			} else {
				a.write(w, http.StatusOK, response)
			}
		}
	}
}

func decodePublicAppleProof(encoded string, maximumBytes int) ([]byte, bool) {
	encoding := base64.RawURLEncoding.Strict()
	if encoded == "" || len(encoded) > encoding.EncodedLen(maximumBytes) {
		return nil, false
	}
	body, err := encoding.DecodeString(encoded)
	return body, err == nil && len(body) > 0 && len(body) <= maximumBytes && encoding.EncodeToString(body) == encoded
}
