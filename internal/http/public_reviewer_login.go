package httpapi

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
)

// The separate public listener authenticates the edge and supplies its validated
// client address. The private and newsletter router never mounts this handler.
func (a *API) publicReviewerLogin(sessions *publicReviewerSessions, trustedSource func(*http.Request) netip.Addr) http.Handler {
	var limits requestLimits
	next := sessions.handler(func(*http.Request) bool { return true }, func(ctx context.Context, account publicReviewerAccount, email, password string) [sha256.Size]byte {
		if account.email != "" && !strings.EqualFold(strings.TrimSpace(email), account.email) {
			return [sha256.Size]byte{}
		}
		credential, err := a.Auth.VerifyPublicReviewer(ctx, email, password, account.id, account.incarnation, func() bool {
			return limits.allowed("account:"+strconv.FormatInt(account.id, 10), 10)
		})
		if err != nil {
			return [sha256.Size]byte{}
		}
		return credential
	}, func(ctx context.Context, account publicReviewerAccount, credential [sha256.Size]byte) bool {
		return a.Store.CheckPublicReviewerIdentity(ctx, account.id, account.incarnation, account.email, credential) == nil
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if trustedSource == nil {
			http.NotFound(w, r)
			return
		}
		source := trustedSource(r).Unmap()
		if !source.IsGlobalUnicast() || source.Zone() != "" {
			http.NotFound(w, r)
			return
		}
		lane, limit := "probe", 30
		switch r.URL.EscapedPath() {
		case publicReviewerBrowserLogin, publicReviewerNativeLogin:
			lane, limit = "login", 15
		case publicReviewerBrowserChallenge, publicReviewerNativeChallenge, publicReviewerBrowserSession, publicReviewerNativeSession, publicReviewerNativeLogout, publicReviewerBrowserLogout:
		default:
			http.NotFound(w, r)
			return
		}
		transport := "native"
		if strings.HasPrefix(r.URL.EscapedPath(), "/api/v1/") {
			transport = "browser"
		}
		if !limits.allowed(transport+":"+lane+":"+source.String(), limit) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "Reviewer access unavailable", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), reviewerSourceKey{}, source)))
	})
}
