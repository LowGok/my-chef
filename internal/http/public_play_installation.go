package httpapi

import (
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

const (
	publicPlayContextSuffix   = "billing/play/installation/context"
	publicPlayChallengeSuffix = "billing/play/installation/challenge"
	publicPlayEnrollSuffix    = "billing/play/installation/enroll"
	publicPlayConfirmSuffix   = "billing/play/installation/confirm"
)

func (a *API) publicPlayInstallation(operation string) http.HandlerFunc {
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
		if !a.throttle(w, r, "play-installation:"+address(r), 30) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		ctx := r.Context()
		registry := billing.PlayInstallationRegistry{Journal: cfg.journal, Verifier: checkout.installation, Revision: checkout.Revision}
		withSession := func(operation func(billing.PlayInstallationSession) error) error {
			return a.Auth.WithPublicNativePurchaseSession(ctx, nativeBearer(r), "android", func(live auth.NativePurchaseSession) error {
				if err := cfg.lifecycle.CheckReady(ctx); err != nil {
					return err
				}
				return operation(playInstallationSession(live))
			})
		}
		var result, slot [32]byte
		var registered bool
		var err error
		switch operation {
		case publicPlayContextSuffix, publicPlayChallengeSuffix:
			var data *struct{}
			if !a.decodeCredentials(w, r, &data) {
				return
			}
			if data == nil {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Send a JSON request object.")
				return
			}
			err = withSession(func(live billing.PlayInstallationSession) error {
				status, now := checkout.AttestationStatus(), time.Now()
				var err error
				slot, registered, err = registry.EnrollmentContext(ctx, live, status, now)
				if err != nil || operation == publicPlayContextSuffix {
					return err
				}
				if registered {
					return billing.ErrUnresolved
				}
				result, err = registry.BeginEnrollment(ctx, live, status, now)
				return err
			})
		case publicPlayEnrollSuffix:
			var data struct {
				Challenge    string   `json:"challenge"`
				Certificates []string `json:"certificates"`
			}
			if !a.decodeCredentials(w, r, &data) {
				return
			}
			nonce, ok := decodePlayInstallationDigest(data.Challenge)
			certs, valid := decodePlayInstallationCertificates(data.Certificates)
			if !ok || !valid {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the installation proof encoding and size.")
				return
			}
			var current billing.PlayInstallationSession
			err = withSession(func(live billing.PlayInstallationSession) error {
				current = live
				return nil
			})
			if err == nil {
				result, err = registry.Enroll(ctx, current, nonce, certs, checkout.AttestationStatus(), func(commit func() error) error {
					return withSession(func(live billing.PlayInstallationSession) error {
						if live != current {
							return auth.ErrSession
						}
						return commit()
					})
				}, time.Now)
			}
		case publicPlayConfirmSuffix:
			var data struct {
				KeyID string `json:"keyId"`
			}
			if !a.decodeCredentials(w, r, &data) {
				return
			}
			id, ok := decodePlayInstallationDigest(data.KeyID)
			if !ok {
				a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the installation key ID.")
				return
			}
			err = withSession(func(live billing.PlayInstallationSession) error {
				return registry.ConfirmEnrollment(ctx, live, id, checkout.AttestationStatus(), time.Now())
			})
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
		case operation == publicPlayContextSuffix:
			a.write(w, http.StatusOK, struct {
				Slot       string `json:"slot"`
				Registered bool   `json:"registered"`
			}{base64.RawURLEncoding.EncodeToString(slot[:]), registered})
		case operation == publicPlayChallengeSuffix:
			a.write(w, http.StatusOK, map[string]string{"slot": base64.RawURLEncoding.EncodeToString(slot[:]),
				"challenge": base64.RawURLEncoding.EncodeToString(result[:])})
		case operation == publicPlayEnrollSuffix:
			a.write(w, http.StatusOK, map[string]string{"keyId": base64.RawURLEncoding.EncodeToString(result[:])})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

func decodePlayInstallationDigest(encoded string) ([32]byte, bool) {
	var digest [32]byte
	if len(encoded) != base64.RawURLEncoding.EncodedLen(len(digest)) {
		return digest, false
	}
	if n, err := base64.RawURLEncoding.Strict().Decode(digest[:], []byte(encoded)); err != nil || n != len(digest) || digest == ([32]byte{}) {
		return [32]byte{}, false
	}
	return digest, true
}

func decodePlayInstallationCertificates(encoded []string) ([][]byte, bool) {
	if len(encoded) < 2 || len(encoded) > 6 {
		return nil, false
	}
	chain := make([][]byte, 0, len(encoded))
	for _, certificate := range encoded {
		if len(certificate) == 0 || len(certificate) > base64.RawURLEncoding.EncodedLen(8<<10) {
			return nil, false
		}
		der, err := base64.RawURLEncoding.Strict().DecodeString(certificate)
		if err != nil || len(der) == 0 || base64.RawURLEncoding.EncodeToString(der) != certificate {
			return nil, false
		}
		chain = append(chain, der)
	}
	return chain, true
}
