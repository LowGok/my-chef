package billing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
)

const appleCallbackBodyLimit = 64 << 10

// NotificationHandler builds the signed notification receiver. The application
// does not register it automatically. Hosting it requires an approved Apple
// callback and the protected journal for the configured environment.
func (p *AppleProvider) NotificationHandler(j *Journal) http.Handler {
	return p.notificationHandler(j, false)
}

// PublicNotificationHandler accepts only the configured production Apple app
// and its current protected journal. It does not expose a server route.
func (p *AppleProvider) PublicNotificationHandler(ctx context.Context, j *Journal) (http.Handler, error) {
	if p == nil || !isPublicAppleProvider(p.cfg) || j == nil || j.generation == "" {
		return nil, ErrStoreUnavailable
	}
	if err := j.CurrentRuntime(ctx); err != nil {
		return nil, err
	}
	if err := checkCompletionStorage(ctx, j.db, "billing_apple_public_finishes", applePublicFinishSchema); err != nil {
		return nil, err
	}
	return p.notificationHandler(j, true), nil
}

func (p *AppleProvider) notificationHandler(j *Journal, public bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if public && j.CurrentRuntime(req.Context()) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		media, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, appleCallbackBodyLimit))
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		var envelope struct {
			SignedPayload string `json:"signedPayload"`
		}
		if err != nil || json.Unmarshal(body, &envelope) != nil || envelope.SignedPayload == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		now := p.now().UTC()
		notice, err := p.verifiedNotice(envelope.SignedPayload, now, public)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if notice != nil {
			if j == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch err := j.retainScopedAppleNotice(req.Context(), *notice, now, public); {
			case errors.Is(err, ErrPurchaseBinding) || (public && errors.Is(err, errUnownedAppleNotice)):
				w.WriteHeader(http.StatusBadRequest)
				return
			case err != nil && !errors.Is(err, errUnownedAppleNotice):
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
