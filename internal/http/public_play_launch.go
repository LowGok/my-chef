package httpapi

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

const (
	publicPlayLaunchSuffix           = "billing/play/launch"
	publicPlayRefusalChallengeSuffix = "billing/play/refusal/challenge"
	publicPlayRefusalSuffix          = "billing/play/refusal"
)

type publicPlayOwnsAccountFenceKey struct{}

func publicPlayOwnsAccountFence(r *http.Request) bool {
	owned, _ := r.Context().Value(publicPlayOwnsAccountFenceKey{}).(bool)
	return owned && r.Method == http.MethodPost && r.URL.Path == nativeDispatchPrefix+publicPlayLaunchSuffix
}

func (a *API) publicPlayOperation(operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := a.Config.PublicSubscriberBilling
		if !info(r).Native || info(r).NativeLane != store.PublicNativeLane || cfg == nil || cfg.primary != a.Store ||
			r.URL.ForceQuery || r.URL.RawQuery != "" || len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Cookie")) != 0 {
			http.NotFound(w, r)
			return
		}
		checkout := cfg.sellers[billing.Play].PlayCheckout
		if checkout == nil || checkout.installation == nil {
			http.NotFound(w, r)
			return
		}
		if !a.throttle(w, r, "play-authorize:"+address(r), 20) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		ctx := r.Context()
		bearer := nativeBearer(r)
		withSession := func(apply func(auth.NativePurchaseSession) error) error {
			return a.Auth.WithPublicNativePurchaseSession(ctx, bearer, "android", func(live auth.NativePurchaseSession) error {
				if err := cfg.lifecycle.CheckReady(ctx); err != nil {
					return err
				}
				return apply(live)
			})
		}
		var expected auth.NativePurchaseSession
		liveFence := func(commit func() error) error {
			return withSession(func(live auth.NativePurchaseSession) error {
				if live != expected {
					return auth.ErrSession
				}
				return commit()
			})
		}
		var response any
		var err error
		switch operation {
		case publicPlayLaunchSuffix:
			var data struct {
				AttemptID      string `json:"attemptId"`
				RequestHash    string `json:"requestHash"`
				IntegrityToken string `json:"integrityToken"`
				Signature      string `json:"signature"`
			}
			if !a.decodeCredentials(w, r, &data) {
				return
			}
			if _, hashOK := decodePlayInstallationDigest(data.RequestHash); !hashOK {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the purchase challenge encoding.")
				return
			}
			signature, ok := a.playInstallationSignature(w, r, data.Signature)
			if !ok {
				return
			}
			var prepared billing.PublicPlayLaunchRequest
			err = withSession(func(live auth.NativePurchaseSession) error {
				expected = live
				var err error
				prepared, err = cfg.journal.PreparedPublicPlayLaunch(ctx, playInstallationSession(live), data.AttemptID,
					checkout.Revision, checkout.Integrity, time.Now())
				return err
			})
			if err == nil {
				providerCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				providerCtx = billing.WithProviderSubmission(providerCtx, func(ctx context.Context) (func(), error) {
					releasePolicy, ok := a.Store.BeginPublicProviderSubmission(cancel)
					if !ok {
						return nil, auth.ErrNativeIdentityPolicy
					}
					releaseApp, err := a.Auth.BeginPublicNativePurchaseSubmission(ctx, bearer, "android", expected)
					if err != nil {
						releasePolicy()
						return nil, err
					}
					release := func() {
						releaseApp()
						releasePolicy()
					}
					if err := cfg.lifecycle.CheckReady(ctx); err != nil {
						release()
						return nil, err
					}
					return release, nil
				})
				response, err = cfg.journal.AuthorizePublicPlayLaunch(providerCtx, prepared, data.RequestHash, data.IntegrityToken,
					signature, checkout.installation, checkout.AttestationStatus(), liveFence, time.Now)
			}
		case publicPlayRefusalChallengeSuffix:
			var data struct {
				AttemptID string `json:"attemptId"`
				Permit    string `json:"permit"`
			}
			if !a.decodeCredentials(w, r, &data) {
				return
			}
			err = withSession(func(live auth.NativePurchaseSession) error {
				var err error
				response, err = cfg.journal.IssuePublicPlayRefusalChallenge(ctx, playInstallationSession(live), data.AttemptID, data.Permit,
					checkout.installation, checkout.AttestationStatus(), time.Now())
				return err
			})
		case publicPlayRefusalSuffix:
			var data struct {
				AttemptID string `json:"attemptId"`
				Permit    string `json:"permit"`
				Challenge string `json:"challenge"`
				Signature string `json:"signature"`
			}
			if !a.decodeCredentials(w, r, &data) {
				return
			}
			nonce, ok := decodePlayInstallationDigest(data.Challenge)
			if !ok {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the refusal challenge encoding.")
				return
			}
			signature, ok := a.playInstallationSignature(w, r, data.Signature)
			if !ok {
				return
			}
			err = withSession(func(live auth.NativePurchaseSession) error { expected = live; return nil })
			if err == nil {
				err = cfg.journal.CompletePublicPlayRefusal(ctx, playInstallationSession(expected), data.AttemptID, data.Permit, nonce,
					signature, checkout.installation, checkout.AttestationStatus(), liveFence, time.Now)
			}
		default:
			http.NotFound(w, r)
			return
		}
		switch {
		case errors.Is(err, auth.ErrSession), errors.Is(err, auth.ErrNativeIdentityPolicy):
			a.err(w, r, err)
		case errors.Is(err, billing.ErrUnresolved):
			http.NotFound(w, r)
		case err != nil:
			a.subscriberError(w, r, err)
		case response == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			a.write(w, http.StatusOK, response)
		}
	}
}

func playInstallationSession(live auth.NativePurchaseSession) billing.PlayInstallationSession {
	return billing.PlayInstallationSession{Owner: live.Owner, Family: live.Family, Access: live.AccessDigest}
}

func (a *API) playInstallationSignature(w http.ResponseWriter, r *http.Request, encoded string) ([]byte, bool) {
	if len(encoded) != 0 && len(encoded) <= base64.RawURLEncoding.EncodedLen(80) {
		signature, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
		if err == nil && base64.RawURLEncoding.EncodeToString(signature) == encoded {
			return signature, true
		}
	}
	a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the installation signature encoding and size.")
	return nil, false
}
