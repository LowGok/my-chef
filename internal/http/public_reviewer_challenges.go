package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

const (
	publicReviewerOrigin                    = "https://mychef.dev"
	publicReviewerBrowserChallenge          = "/api/v1/reviewer/challenge"
	publicReviewerBrowserLogin              = "/api/v1/reviewer/login"
	publicReviewerNativeChallenge           = "/api/native/app/v1/reviewer/challenge"
	publicReviewerNativeLogin               = "/api/native/app/v1/reviewer/login"
	publicReviewerProofHeader               = "X-MyChef-Reviewer-Proof"
	publicReviewerCookie                    = "__Host-mychef-reviewer"
	publicReviewerChallengeTTL              = 2 * time.Minute
	maxPublicReviewerChallengesPerTransport = 128
	maxPublicReviewerChallengesPerClient    = 16
)

// The authenticated public listener supplies the current reviewer policy. A
// closed listener supplies the zero value; callers never choose a revision.
type publicReviewerPolicy struct {
	revision int64
	closesAt time.Time
}

func (p publicReviewerPolicy) active(now time.Time) bool {
	return p.revision > 0 && now.Before(p.closesAt)
}

type reviewerSourceKey struct{}

func reviewerSource(r *http.Request) netip.Addr {
	source, _ := r.Context().Value(reviewerSourceKey{}).(netip.Addr)
	return source
}

type publicReviewerChallenge struct {
	source    netip.Addr
	proof     [sha256.Size]byte
	browser   bool
	revision  int64
	expiresAt time.Time
}

// This holds short-lived pre-authentication state only. It never contains an
// account session or credentials. Restart invalidates every outstanding proof.
type publicReviewerChallenges struct {
	mu       sync.Mutex
	entries  map[[sha256.Size]byte]publicReviewerChallenge
	revision int64
}

func reviewerRequest(r *http.Request, browserPath, nativePath string) (browser, ok bool) {
	if r.Method != http.MethodPost || r.URL.ForceQuery || r.URL.RawQuery != "" || len(r.Header.Values("Authorization")) != 0 {
		return false, false
	}
	origins := r.Header.Values("Origin")
	switch r.URL.EscapedPath() {
	case browserPath:
		return true, len(origins) == 1 && origins[0] == publicReviewerOrigin
	case nativePath:
		return false, len(origins) == 0 && len(r.Header.Values("Cookie")) == 0
	default:
		return false, false
	}
}

func (c *publicReviewerChallenges) issue(w http.ResponseWriter, r *http.Request, policy publicReviewerPolicy, now time.Time) {
	w.Header().Set("Cache-Control", "no-store")
	browser, ok := reviewerRequest(r, publicReviewerBrowserChallenge, publicReviewerNativeChallenge)
	if !ok || !policy.active(now) {
		http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
		return
	}

	var proof, handle [32]byte
	if _, err := rand.Read(proof[:]); err != nil {
		http.Error(w, "Reviewer access unavailable", http.StatusServiceUnavailable)
		return
	}
	handle = proof
	if browser {
		if _, err := rand.Read(handle[:]); err != nil {
			http.Error(w, "Reviewer access unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	entry := publicReviewerChallenge{
		proof: sha256.Sum256(proof[:]), browser: browser, revision: policy.revision, source: reviewerSource(r),
		expiresAt: now.Add(publicReviewerChallengeTTL),
	}
	if policy.closesAt.Before(entry.expiresAt) {
		entry.expiresAt = policy.closesAt
	}
	if !c.remember(sha256.Sum256(handle[:]), entry, now) {
		http.Error(w, "Reviewer access unavailable", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if browser {
		http.SetCookie(w, &http.Cookie{
			Name: publicReviewerCookie, Value: base64.RawURLEncoding.EncodeToString(handle[:]),
			Path: "/", Expires: entry.expiresAt, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
		})
	}
	_ = json.NewEncoder(w).Encode(struct {
		Proof     string    `json:"proof"`
		ExpiresAt time.Time `json:"expiresAt"`
	}{base64.RawURLEncoding.EncodeToString(proof[:]), entry.expiresAt})
}

func (c *publicReviewerChallenges) reset(revision int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revision = revision
	c.entries = nil
}

func (c *publicReviewerChallenges) remember(key [sha256.Size]byte, entry publicReviewerChallenge, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revision != entry.revision {
		return false
	}
	var transportCount, clientCount int
	for key, previous := range c.entries {
		if !now.Before(previous.expiresAt) {
			delete(c.entries, key)
		} else if previous.browser == entry.browser {
			transportCount++
			if previous.source == entry.source {
				clientCount++
			}
		}
	}
	if _, exists := c.entries[key]; exists || transportCount >= maxPublicReviewerChallengesPerTransport || clientCount >= maxPublicReviewerChallengesPerClient {
		return false
	}
	if c.entries == nil {
		c.entries = make(map[[sha256.Size]byte]publicReviewerChallenge)
	}
	c.entries[key] = entry
	return true
}

func reviewerSecretHash(value string) ([sha256.Size]byte, bool) {
	var secret [32]byte
	if len(value) != base64.RawURLEncoding.EncodedLen(len(secret)) {
		return [sha256.Size]byte{}, false
	}
	n, err := base64.RawURLEncoding.Strict().Decode(secret[:], []byte(value))
	if err != nil || n != len(secret) {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(secret[:]), true
}

// Successful consumption authorizes one credential check, not a session. The
// login transaction must verify the account and ongoing policy independently.
func (c *publicReviewerChallenges) consume(r *http.Request, policy publicReviewerPolicy, now time.Time) bool {
	browser, ok := reviewerRequest(r, publicReviewerBrowserLogin, publicReviewerNativeLogin)
	proofs := r.Header.Values(publicReviewerProofHeader)
	if !ok || !policy.active(now) || len(proofs) != 1 {
		return false
	}
	proof, ok := reviewerSecretHash(proofs[0])
	if !ok {
		return false
	}
	key := proof
	if browser {
		cookies := r.CookiesNamed(publicReviewerCookie)
		if len(cookies) != 1 {
			return false
		}
		key, ok = reviewerSecretHash(cookies[0].Value)
		if !ok {
			return false
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	entry, found := c.entries[key]
	if !found || entry.browser != browser || entry.source != reviewerSource(r) || c.revision != policy.revision || entry.revision != policy.revision || !now.Before(entry.expiresAt) || subtle.ConstantTimeCompare(proof[:], entry.proof[:]) != 1 {
		return false
	}
	delete(c.entries, key)
	return true
}

// Only the dedicated public app listener may mount this handler. Its admission
// callback binds the current policy and applies the trusted-client rate limit
// before any challenge is created or consumed.
func (c *publicReviewerChallenges) handler(
	admit func(*http.Request) publicReviewerPolicy,
	login func(http.ResponseWriter, *http.Request, publicReviewerPolicy),
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if admit == nil || login == nil {
			http.NotFound(w, r)
			return
		}
		switch r.URL.EscapedPath() {
		case publicReviewerBrowserChallenge, publicReviewerNativeChallenge:
			c.issue(w, r, admit(r), time.Now().UTC())
		case publicReviewerBrowserLogin, publicReviewerNativeLogin:
			policy := admit(r)
			if !c.consume(r, policy, time.Now().UTC()) {
				http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
				return
			}
			login(w, r, policy)
		default:
			http.NotFound(w, r)
		}
	})
}
