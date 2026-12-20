package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"time"
)

const reviewerResponseLimit = 4 << 20

// PublicReviewerRelay is served only by the connector-peer-verified Unix
// listener. The transport must authenticate the backend Unix listener.
func PublicReviewerRelay(backend http.RoundTripper) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		route, matched := reviewerLocalRoute(r)
		address := reviewerWireAddress(r.Header, "Cf-Connecting-Ip")
		header, valid := reviewerWireHeaders(r, route)
		if !matched || !address.IsValid() || !valid {
			http.NotFound(w, r)
			return
		}
		body, ok := reviewerWireBody(r, route.bodyLimit)
		if !ok {
			http.Error(w, "Invalid reviewer request", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		target := &url.URL{Scheme: "http", Host: reviewerHost, Path: r.URL.Path, RawQuery: r.URL.RawQuery}
		// No redirects or request-replay policy. A mutation is passed to the
		// single bound backend connection once, even on an uncertain outcome.
		request, err := http.NewRequestWithContext(ctx, r.Method, target.String(), bytes.NewReader(body))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		request.GetBody = nil
		request.Header = header
		request.Header.Set(publicReviewerClientIPHeader, address.String())
		response, err := backend.RoundTrip(request)
		if err != nil {
			http.Error(w, "Reviewer temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		defer func() { _ = response.Body.Close() }()
		cookies, ok := reviewerResponseCookies(response, route, r.URL.Path)
		if response.StatusCode < 200 || (response.StatusCode >= 300 && response.StatusCode < 400) || !ok {
			http.Error(w, "Reviewer temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		payload, err := io.ReadAll(io.LimitReader(response.Body, reviewerResponseLimit+1))
		if err != nil || len(payload) > reviewerResponseLimit {
			http.Error(w, "Reviewer temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		for _, name := range []string{"Content-Type", "Retry-After", "X-MyChef-User"} {
			if values := response.Header.Values(name); len(values) == 1 {
				w.Header().Set(name, values[0])
			}
		}
		for _, cookie := range cookies {
			http.SetCookie(w, cookie)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(payload)
	})
}

func reviewerResponseCookies(response *http.Response, route reviewerWireRoute, path string) ([]*http.Cookie, bool) {
	raw := response.Header.Values("Set-Cookie")
	if len(raw) == 0 {
		return nil, true
	}
	if len(raw) != 1 || route.cookieOut == "" {
		return nil, false
	}
	cookie, err := http.ParseSetCookie(raw[0])
	if err != nil || cookie.Name != route.cookieOut || cookie.Domain != "" || cookie.Path != "/" ||
		!cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode ||
		cookie.Partitioned || len(cookie.Unparsed) != 0 {
		return nil, false
	}
	if path == publicReviewerBrowserLogout {
		return []*http.Cookie{cookie}, response.StatusCode == http.StatusNoContent && cookie.MaxAge < 0 && cookie.Value == ""
	}
	return []*http.Cookie{cookie}, response.StatusCode == http.StatusOK && cookie.MaxAge >= 0 && cookie.Value != ""
}
