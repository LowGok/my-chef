package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const publicReviewerClientIPHeader = "X-MyChef-Client-Ip"
const publicReviewerPolicyPath = "/api/native/app/v1/identity-status"

var accessTeamName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type publicReviewerAccess struct {
	verifier        *oidc.IDTokenVerifier
	serviceClientID string
}

// The configured team is the only key source. Never discover an issuer or URL
// from a request, and keep a single key set so routine checks reuse rotated keys.
func newPublicReviewerAccess(ctx context.Context, team, audience, clientID string) (*publicReviewerAccess, error) {
	if !accessTeamName.MatchString(team) || audience == "" || clientID == "" ||
		strings.ContainsAny(audience+clientID, " \t\r\n") {
		return nil, errors.New("incomplete app reviewer Access configuration")
	}
	issuer := "https://" + team + ".cloudflareaccess.com"
	client := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	keys := oidc.NewRemoteKeySet(oidc.ClientContext(ctx, client), issuer+"/cdn-cgi/access/certs")
	return &publicReviewerAccess{
		verifier: oidc.NewVerifier(issuer, keys, &oidc.Config{
			ClientID: audience, SupportedSigningAlgs: []string{oidc.RS256},
		}),
		serviceClientID: clientID,
	}, nil
}

// A caller-supplied forwarding header alone has no authority. The app edge
// replaces the reserved IP header before sending the service-authenticated request.
func (a *publicReviewerAccess) clientAddress(r *http.Request) netip.Addr {
	assertions := r.Header.Values("Cf-Access-Jwt-Assertion")
	addresses := r.Header.Values(publicReviewerClientIPHeader)
	if a == nil || a.verifier == nil || a.serviceClientID == "" || len(assertions) != 1 ||
		assertions[0] == "" || len(assertions[0]) > 4096 || len(addresses) != 1 {
		return netip.Addr{}
	}
	token, err := a.verifier.Verify(r.Context(), assertions[0])
	if err != nil {
		return netip.Addr{}
	}
	var claims struct {
		Type      string          `json:"type"`
		ClientID  string          `json:"common_name"`
		Subject   json.RawMessage `json:"sub"`
		NotBefore *int64          `json:"nbf"`
	}
	now := time.Now()
	if token.Claims(&claims) != nil || len(token.Audience) != 1 || !token.Expiry.After(now) ||
		token.IssuedAt.IsZero() || token.IssuedAt.After(now) ||
		claims.Type != "app" || claims.ClientID != a.serviceClientID ||
		(len(claims.Subject) != 0 && string(claims.Subject) != `""`) ||
		(claims.NotBefore != nil && *claims.NotBefore > now.Unix()) {
		return netip.Addr{}
	}
	addr, err := netip.ParseAddr(addresses[0])
	if err != nil || addr.Zone() != "" || !addr.Unmap().IsGlobalUnicast() {
		return netip.Addr{}
	}
	return addr.Unmap()
}

// Serve reviewer routes and explicitly admitted public routes on the app listener.
// The dedicated handler has no fallback into Preview, private Pilot or newsletter.
func (a *API) publicReviewerEntry(sessions *publicReviewerSessions, access *publicReviewerAccess) http.Handler {
	login := a.publicReviewerLogin(sessions, access.clientAddress)
	ordinary := a.publicOrdinaryRoutes(sessions, access)
	var coreLimits, watchLimits requestLimits
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.IsAbs() || r.URL.Opaque != "" || r.URL.ForceQuery {
			http.NotFound(w, r)
			return
		}
		if a.publicSubscriber(w, r, sessions, access) {
			return
		}
		if ordinary(w, r) {
			return
		}
		if route, ok := matchPublicReviewerCore(r); ok {
			client := access.clientAddress(r)
			if !client.IsValid() {
				http.NotFound(w, r)
				return
			}
			if !coreLimits.allowed(r.Method+":"+client.String(), 60) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "Reviewer access unavailable", http.StatusTooManyRequests)
				return
			}
			a.publicReviewerCore(w, r, sessions, route)
			return
		}
		if r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		if r.URL.EscapedPath() != publicReviewerPolicyPath {
			login.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.Header.Values("Authorization")) != 0 ||
			len(r.Header.Values("Cookie")) != 0 || !access.clientAddress(r).IsValid() {
			http.NotFound(w, r)
			return
		}
		// Subscribe before reading the revision to avoid missing a withdrawal.
		var changed <-chan struct{}
		if strings.HasPrefix(r.Header.Get("Accept"), "application/json; watch=") {
			// One foreground phone renews twenty times per minute. Allow
			// eight phones on a shared address plus reconnection headroom.
			if !watchLimits.allowed(access.clientAddress(r).String(), 180) {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			changed = sessions.ordinaryWatch()
		}
		policy, _ := sessions.snapshot()
		mode := "closed"
		active := false
		var revision int64
		if policy.active(time.Now()) {
			mode, revision = "reviewer", policy.revision
		} else if a.Store != nil {
			ordinary, err := a.Store.PublicNativeIdentityPolicy(r.Context())
			if err != nil {
				http.Error(w, "App temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			if changed != nil && ordinary.Active && r.Header.Get("Accept") == "application/json; watch="+strconv.FormatInt(ordinary.Revision, 10) {
				select {
				case <-r.Context().Done():
					return
				case <-changed:
				case <-time.After(3 * time.Second):
				}
				ordinary, err = a.Store.PublicNativeIdentityPolicy(r.Context())
				if err != nil {
					http.Error(w, "App temporarily unavailable", http.StatusServiceUnavailable)
					return
				}
			}
			if ordinary.Active {
				active, mode, revision = true, "open", ordinary.Revision
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Active   bool   `json:"active"`
			Mode     string `json:"mode"`
			Revision int64  `json:"revision,omitempty"`
		}{Active: active, Mode: mode, Revision: revision})
	})
}

// PublicReviewerEntry creates a closed reviewer listener and its local control.
// The approved account alone grants no session and no permit survives restart.
func (a *API) PublicReviewerEntry(ctx context.Context, team, audience, serviceID string,
	accountID int64, incarnation string,
) (http.Handler, *PublicReviewerControl, error) {
	access, err := newPublicReviewerAccess(ctx, team, audience, serviceID)
	if err != nil {
		return nil, nil, err
	}
	control := newPublicReviewerControl(a.Store, publicReviewerAccount{id: accountID, incarnation: incarnation})
	return a.publicReviewerEntry(&control.sessions, access), control, nil
}
