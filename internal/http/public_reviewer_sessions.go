package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
)

const (
	publicReviewerBrowserSession = "/api/v1/reviewer/session"
	publicReviewerNativeSession  = "/api/native/app/v1/reviewer/session"
	publicReviewerBrowserLogout  = "/api/v1/reviewer/logout"
	publicReviewerNativeLogout   = "/api/native/app/v1/reviewer/logout"
	publicReviewerSessionCookie  = "__Host-mychef-reviewer-session"
	publicReviewerSessionTTL     = 30 * time.Minute
	maxPublicReviewerSessions    = 32
)

// A permit identifies an approved synthetic account and its current incarnation.
type publicReviewerAccount struct {
	id          int64
	incarnation string
	email       string
}

type publicReviewerSession struct {
	browser    bool
	expiresAt  time.Time
	credential [sha256.Size]byte
}

// Reviewer cookies and bearers live outside the normal browser and native
// session stores. No normal API handler accepts them as account authority.
type publicReviewerSessions struct {
	challenges      publicReviewerChallenges
	mu              sync.RWMutex
	ordinaryChanged chan struct{}
	policy          publicReviewerPolicy
	account         publicReviewerAccount
	latest          int64
	entries         map[[sha256.Size]byte]publicReviewerSession
}

// Subscribe before reading the policy so a change between lookup and wait
// cannot be missed. Never hold the session lock or a store fence while waiting.
func (s *publicReviewerSessions) ordinaryWatch() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ordinaryChanged == nil {
		s.ordinaryChanged = make(chan struct{})
	}
	return s.ordinaryChanged
}

func (s *publicReviewerSessions) notifyOrdinaryChange() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ordinaryChanged != nil {
		close(s.ordinaryChanged)
		s.ordinaryChanged = nil
	}
}

func (s *publicReviewerSessions) open(policy publicReviewerPolicy, account publicReviewerAccount) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	incarnation, err := hex.DecodeString(account.incarnation)
	if !policy.active(time.Now()) || policy.revision <= s.latest || account.id <= 0 || err != nil || len(incarnation) != 16 {
		return false
	}
	s.latest, s.policy, s.account = policy.revision, policy, account
	s.entries = make(map[[sha256.Size]byte]publicReviewerSession)
	s.challenges.reset(policy.revision)
	return true
}

func (s *publicReviewerSessions) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policy, s.account, s.entries = publicReviewerPolicy{}, publicReviewerAccount{}, nil
	s.challenges.reset(0)
}

func (s *publicReviewerSessions) snapshot() (publicReviewerPolicy, publicReviewerAccount) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policy, s.account
}

// The caller supplies admission from the authenticated public listener and a
// verifier that only accepts the configured synthetic account. Do not mount
// this component on a common private or newsletter handler.
func (s *publicReviewerSessions) handler(
	admit func(*http.Request) bool,
	verify func(context.Context, publicReviewerAccount, string, string) [sha256.Size]byte,
	eligible func(context.Context, publicReviewerAccount, [sha256.Size]byte) bool,
) http.Handler {
	gate := s.challenges.handler(func(*http.Request) publicReviewerPolicy {
		policy, _ := s.snapshot()
		return policy
	}, func(w http.ResponseWriter, r *http.Request, policy publicReviewerPolicy) {
		current, account := s.snapshot()
		if current != policy {
			http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
			return
		}
		credential := reviewerCredentials(w, r, account, verify)
		if credential == ([sha256.Size]byte{}) {
			http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
			return
		}
		s.issue(w, policy, account, r.URL.EscapedPath() == publicReviewerBrowserLogin, credential)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if admit == nil || verify == nil || !admit(r) {
			http.NotFound(w, r)
			return
		}
		path := r.URL.EscapedPath()
		if path == publicReviewerNativeLogout || path == publicReviewerBrowserLogout {
			browser := path == publicReviewerBrowserLogout
			key, ok := reviewerSessionKey(r, browser)
			if !ok || r.Method != http.MethodPost || r.ContentLength != 0 || r.URL.ForceQuery || r.URL.RawQuery != "" {
				http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
				return
			}
			s.mu.Lock()
			if entry, found := s.entries[key]; found && entry.browser == browser {
				delete(s.entries, key)
			}
			s.mu.Unlock()
			if browser {
				http.SetCookie(w, &http.Cookie{
					Name: publicReviewerSessionCookie, Path: "/", MaxAge: -1,
					Expires: time.Unix(1, 0).UTC(), Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
				})
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if path != publicReviewerBrowserSession && path != publicReviewerNativeSession {
			gate.ServeHTTP(w, r)
			return
		}
		if !s.load(r, path == publicReviewerBrowserSession, eligible) {
			http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"reviewer": true})
	})
}

func reviewerCredentials(w http.ResponseWriter, r *http.Request, account publicReviewerAccount, verify func(context.Context, publicReviewerAccount, string, string) [sha256.Size]byte) [sha256.Size]byte {
	var input struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Email == "" || input.Password == "" {
		return [sha256.Size]byte{}
	}
	return verify(r.Context(), account, input.Email, input.Password)
}

func (s *publicReviewerSessions) issue(w http.ResponseWriter, policy publicReviewerPolicy, account publicReviewerAccount, browser bool, credential [sha256.Size]byte) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		http.Error(w, "Reviewer access unavailable", http.StatusServiceUnavailable)
		return
	}
	key := sha256.Sum256(secret[:])
	s.mu.Lock()
	now := time.Now().UTC()
	if s.policy != policy || s.account != account || !s.policy.active(now) {
		s.mu.Unlock()
		http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
		return
	}
	for key, entry := range s.entries {
		if !now.Before(entry.expiresAt) {
			delete(s.entries, key)
		}
	}
	if _, exists := s.entries[key]; exists || len(s.entries) >= maxPublicReviewerSessions {
		s.mu.Unlock()
		http.Error(w, "Reviewer access unavailable", http.StatusServiceUnavailable)
		return
	}
	expiresAt := now.Add(publicReviewerSessionTTL)
	if policy.closesAt.Before(expiresAt) {
		expiresAt = policy.closesAt
	}
	s.entries[key] = publicReviewerSession{browser: browser, expiresAt: expiresAt, credential: credential}
	s.mu.Unlock()
	token := hex.EncodeToString(secret[:])
	csrf := ""
	if browser {
		http.SetCookie(w, &http.Cookie{
			Name: publicReviewerSessionCookie, Value: token, Path: "/", Expires: expiresAt,
			Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
		})
		csrf, token = auth.CSRF(token), ""
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Reviewer  bool      `json:"reviewer"`
		ExpiresAt time.Time `json:"expiresAt"`
		Token     string    `json:"token,omitempty"`
		CSRFToken string    `json:"csrfToken,omitempty"`
	}{Reviewer: true, ExpiresAt: expiresAt, Token: token, CSRFToken: csrf})
}

func (s *publicReviewerSessions) load(r *http.Request, browser bool, eligible func(context.Context, publicReviewerAccount, [sha256.Size]byte) bool) bool {
	if eligible == nil || r.Method != http.MethodGet || r.URL.ForceQuery || r.URL.RawQuery != "" {
		return false
	}
	key, ok := reviewerSessionKey(r, browser)
	if !ok {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.activeSession(key, browser, time.Now())
	if !ok {
		return false
	}
	ctx, cancel := context.WithDeadline(r.Context(), entry.expiresAt)
	defer cancel()
	return eligible(ctx, s.account, entry.credential) && ctx.Err() == nil
}

func reviewerSessionKey(r *http.Request, browser bool) ([sha256.Size]byte, bool) {
	var key [sha256.Size]byte
	var token string
	authorization := r.Header.Values("Authorization")
	if browser {
		cookies := r.CookiesNamed(publicReviewerSessionCookie)
		if len(authorization) != 0 || len(cookies) != 1 {
			return key, false
		}
		token = cookies[0].Value
		if r.Method != http.MethodGet {
			origins := r.Header.Values("Origin")
			proofs := r.Header.Values("X-CSRF-Token")
			if len(origins) != 1 || origins[0] != publicReviewerOrigin || len(proofs) != 1 || !auth.ValidCSRF(token, proofs[0]) {
				return key, false
			}
		}
	} else {
		if len(authorization) != 1 || len(r.Header.Values("Cookie")) != 0 || len(r.Header.Values("Origin")) != 0 {
			return key, false
		}
		value, ok := strings.CutPrefix(authorization[0], "Bearer ")
		if !ok {
			return key, false
		}
		token = value
	}
	if len(token) != 64 {
		return key, false
	}
	secret, err := hex.DecodeString(token)
	if err != nil || hex.EncodeToString(secret) != token {
		return key, false
	}
	return sha256.Sum256(secret), true
}

// The caller holds the session lock while checking and admitting work.
func (s *publicReviewerSessions) activeSession(key [sha256.Size]byte, browser bool, now time.Time) (publicReviewerSession, bool) {
	entry, found := s.entries[key]
	return entry, found && s.policy.active(now) && entry.browser == browser && now.Before(entry.expiresAt)
}
