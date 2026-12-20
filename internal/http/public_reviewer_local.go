package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const reviewerHost = "mychef.dev"

type reviewerWireRoute struct {
	browser   bool
	bodyLimit int64
	proof     bool
	session   bool
	cookieIn  string
	cookieOut string
}

func reviewerLocalRoute(r *http.Request) (reviewerWireRoute, bool) {
	if r.Host != reviewerHost || r.URL.IsAbs() || r.URL.Opaque != "" || r.URL.ForceQuery ||
		r.URL.RawPath != "" || r.URL.Path != r.URL.EscapedPath() || r.Header.Get("Upgrade") != "" ||
		(r.RequestURI != "" && r.RequestURI != r.URL.RequestURI()) {
		return reviewerWireRoute{}, false
	}
	for _, connection := range r.Header.Values("Connection") {
		if !strings.EqualFold(connection, "close") && !strings.EqualFold(connection, "keep-alive") {
			return reviewerWireRoute{}, false
		}
	}
	path := r.URL.Path
	browser := strings.HasPrefix(path, "/api/v1/")
	switch {
	case path == publicReviewerPolicyPath:
		return reviewerWireRoute{}, r.Method == http.MethodGet && r.URL.RawQuery == ""
	case path == publicReviewerBrowserChallenge || path == publicReviewerNativeChallenge:
		route := reviewerWireRoute{browser: browser}
		if browser {
			route.cookieOut = publicReviewerCookie
		}
		return route, r.Method == http.MethodPost && r.URL.RawQuery == ""
	case path == publicReviewerBrowserLogin || path == publicReviewerNativeLogin:
		route := reviewerWireRoute{browser: browser, bodyLimit: 4096, proof: true}
		if browser {
			route.cookieIn, route.cookieOut = publicReviewerCookie, publicReviewerSessionCookie
		}
		return route, r.Method == http.MethodPost && r.URL.RawQuery == ""
	case path == publicReviewerBrowserSession || path == publicReviewerNativeSession:
		return reviewerSessionWire(browser), r.Method == http.MethodGet && r.URL.RawQuery == ""
	case path == publicReviewerBrowserLogout || path == publicReviewerNativeLogout:
		route := reviewerSessionWire(browser)
		if browser {
			route.cookieOut = publicReviewerSessionCookie
		}
		return route, r.Method == http.MethodPost && r.URL.RawQuery == ""
	default:
		if core, ok := matchPublicReviewerCore(r); ok {
			if core.path == "menus" {
				if _, err := reviewerMenuQuery(r.URL.RawQuery); err != nil {
					return reviewerWireRoute{}, false
				}
			}
			route := reviewerSessionWire(core.browser)
			if r.Method == http.MethodPut {
				route.bodyLimit = 64 << 10
			}
			return route, true
		}
	}
	return reviewerWireRoute{}, false
}

func reviewerSessionWire(browser bool) reviewerWireRoute {
	route := reviewerWireRoute{browser: browser, session: true}
	if browser {
		route.cookieIn = publicReviewerSessionCookie
	}
	return route
}

func reviewerWireAddress(header http.Header, name string) netip.Addr {
	values := header.Values(name)
	if len(values) != 1 || len(values[0]) > 45 {
		return netip.Addr{}
	}
	address, err := netip.ParseAddr(values[0])
	if err != nil || address.Zone() != "" || !address.Unmap().IsGlobalUnicast() {
		return netip.Addr{}
	}
	return address.Unmap()
}

func reviewerWireHeaders(r *http.Request, route reviewerWireRoute) (http.Header, bool) {
	out := make(http.Header)
	for _, rule := range []struct {
		name    string
		allowed bool
	}{
		{"Accept", true},
		{"Content-Type", route.bodyLimit > 0},
		{"Authorization", !route.browser && route.session},
		{"Origin", route.browser},
		{"X-CSRF-Token", route.browser && route.session && r.Method != http.MethodGet},
		{publicReviewerProofHeader, route.proof},
	} {
		values := r.Header.Values(rule.name)
		if len(values) > 1 || (len(values) != 0 && !rule.allowed) {
			return nil, false
		}
		if len(values) == 1 {
			out.Set(rule.name, values[0])
		}
	}
	if route.browser {
		origin := out.Get("Origin")
		if (origin != "" || r.Method != http.MethodGet) && origin != publicReviewerOrigin {
			return nil, false
		}
	}
	for _, name := range []string{publicReviewerCookie, publicReviewerSessionCookie} {
		cookies := r.CookiesNamed(name)
		if len(cookies) > 1 || (len(cookies) == 1 && !route.browser) {
			return nil, false
		}
		if len(cookies) == 1 && name == route.cookieIn {
			out.Set("Cookie", cookies[0].String())
		}
	}
	return out, true
}

func reviewerWireBody(r *http.Request, limit int64) ([]byte, bool) {
	if limit == 0 {
		return nil, r.ContentLength == 0 && len(r.TransferEncoding) == 0
	}
	if r.ContentLength > limit || r.Body == nil {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	return body, err == nil && int64(len(body)) <= limit
}

func (a *API) reviewerOrdinaryClosed(ctx context.Context) bool {
	policy, err := a.Store.PublicNativeIdentityPolicy(ctx)
	return err == nil && !policy.Active && policy.SyncUntil <= time.Now().Unix()
}

// PublicReviewerLocalEntry is served only by the descriptor-activated, peer
// verified backend listener. It never mounts ordinary or subscriber routes.
func (a *API) PublicReviewerLocalEntry(ctx context.Context, accountID int64, incarnation string) (http.Handler, *PublicReviewerControl, error) {
	if a == nil || a.Store == nil || !a.reviewerOrdinaryClosed(ctx) {
		return nil, nil, errors.New("reviewer Unix ingress requires closed ordinary policy")
	}
	control := newPublicReviewerControl(a.Store, publicReviewerAccount{id: accountID, incarnation: incarnation})
	address := func(r *http.Request) netip.Addr { return reviewerWireAddress(r.Header, publicReviewerClientIPHeader) }
	login := a.publicReviewerLogin(&control.sessions, address)
	var limits requestLimits
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		route, matched := reviewerLocalRoute(r)
		client := address(r)
		header, valid := reviewerWireHeaders(r, route)
		if !matched || !client.IsValid() || !valid {
			http.NotFound(w, r)
			return
		}
		body, ok := reviewerWireBody(r, route.bodyLimit)
		if !ok {
			http.Error(w, "Invalid reviewer request", http.StatusBadRequest)
			return
		}
		if !a.Store.PublicNativeIdentityWork.TryRLock() {
			http.NotFound(w, r)
			return
		}
		defer a.Store.PublicNativeIdentityWork.RUnlock()
		if !a.reviewerOrdinaryClosed(r.Context()) {
			http.NotFound(w, r)
			return
		}
		header.Set(publicReviewerClientIPHeader, client.String())
		request := r.Clone(r.Context())
		request.Header = header
		request.Body, request.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		if request.URL.Path == publicReviewerPolicyPath {
			policy, _ := control.sessions.snapshot()
			mode := "closed"
			var revision int64
			if policy.active(time.Now()) {
				mode, revision = "reviewer", policy.revision
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(struct {
				Active   bool   `json:"active"`
				Mode     string `json:"mode"`
				Revision int64  `json:"revision,omitempty"`
			}{Mode: mode, Revision: revision})
			return
		}
		if core, ok := matchPublicReviewerCore(request); ok {
			if !limits.allowed(request.Method+":"+client.String(), 60) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "Reviewer access unavailable", http.StatusTooManyRequests)
				return
			}
			a.publicReviewerCore(w, request, &control.sessions, core)
			return
		}
		login.ServeHTTP(w, request)
	})
	return handler, control, nil
}
