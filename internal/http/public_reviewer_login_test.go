package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicReviewerLoginUsesOnlyVerifiedSyntheticAccount(t *testing.T) {
	a, private := testAPI(t)
	const password = "Fixture test 2026!"
	create := func(email, username string, verified bool) store.User {
		t.Helper()
		u, err := a.Auth.Register(t.Context(), auth.Registration{Email: email, Username: username, Password: password, FirstName: "Fixture", LastName: "Reviewer"})
		if err != nil {
			t.Fatal("could not create disposable test account")
		}
		if verified && a.Store.DB.WithContext(t.Context()).Model(&store.User{}).Where("user_id = ?", u.ID).Update("email_verified_at", time.Now().Unix()).Error != nil {
			t.Fatal("could not verify disposable test account")
		}
		return u
	}
	reviewer := create("reviewer@example.test", "reviewer", true)
	ordinary := create("ordinary@example.test", "ordinary", true)
	profile, err := a.Store.AccountProfile(t.Context(), reviewer)
	if err != nil || len(profile.AccountInstance) != 32 {
		t.Fatal("no reviewer incarnation on the disposable account")
	}
	var sessions publicReviewerSessions
	policy := publicReviewerPolicy{revision: 1, closesAt: time.Now().Add(time.Hour)}
	if !sessions.open(policy, publicReviewerAccount{id: reviewer.ID, incarnation: profile.AccountInstance}) {
		t.Fatal("reviewer window did not open")
	}
	public := a.publicReviewerLogin(&sessions, func(*http.Request) netip.Addr { return netip.MustParseAddr("192.0.2.1") })
	login := func(address string) *http.Response {
		t.Helper()
		proof, _ := sessionFixtureChallenge(t, public, publicReviewerNativeChallenge, "")
		body, err := json.Marshal(map[string]string{"email": address, "password": password})
		if err != nil {
			t.Fatal("fixture request failed to serialize")
		}
		return reviewerSessionCall(public, http.MethodPost, publicReviewerNativeLogin, "", proof, "", string(body)).Result()
	}
	for i := 0; i < 10; i++ {
		if denied := login(ordinary.Email); denied.StatusCode != http.StatusForbidden {
			t.Fatalf("ordinary account received status %d", denied.StatusCode)
		}
	}
	approved := login(reviewer.Email)
	var result struct{ Token string }
	if approved.StatusCode != http.StatusOK || json.NewDecoder(approved.Body).Decode(&result) != nil || len(result.Token) != 64 {
		t.Fatal("unrelated login attempts exhausted the approved account's budget")
	}
	if reviewerSessionCall(public, http.MethodGet, publicReviewerNativeSession, "", "", result.Token, "").Code != http.StatusOK {
		t.Fatal("reviewer bearer could not authenticate to the public reviewer session route")
	}
	if reviewerSessionCall(private, http.MethodGet, "/api/native/v1/profile", "", "", result.Token, "").Code != http.StatusUnauthorized {
		t.Fatal("reviewer bearer authenticated in Preview")
	}
	server := httptest.NewTLSServer(public)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal("could not create disposable TLS cookie jar")
	}
	post := func(path, proof, body string) *http.Response {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal("could not create disposable TLS request")
		}
		request.Header.Set("Origin", publicReviewerOrigin)
		request.Header.Set("Content-Type", "application/json")
		if proof != "" {
			request.Header.Set(publicReviewerProofHeader, proof)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal("disposable TLS request failed")
		}
		t.Cleanup(func() { _ = response.Body.Close() })
		return response
	}
	var browserProof struct{ Proof string }
	challenge := post(publicReviewerBrowserChallenge, "", "")
	if challenge.StatusCode != http.StatusOK || json.NewDecoder(challenge.Body).Decode(&browserProof) != nil || browserProof.Proof == "" {
		t.Fatal("TLS browser challenge was unavailable")
	}
	input, err := json.Marshal(map[string]string{"email": reviewer.Email, "password": password})
	if err != nil {
		t.Fatal("could not encode fixture input")
	}
	if response := post(publicReviewerBrowserLogin, browserProof.Proof, string(input)); response.StatusCode != http.StatusOK {
		t.Fatalf("TLS browser sign-in returned %d", response.StatusCode)
	}
	checkBrowserSession := func(want int) {
		t.Helper()
		response, err := client.Get(server.URL + publicReviewerBrowserSession)
		if err != nil {
			t.Fatal("could not check TLS browser session")
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != want {
			t.Fatalf("TLS browser session returned %d, want %d", response.StatusCode, want)
		}
	}
	checkBrowserSession(http.StatusOK)
	sessions.close()
	checkBrowserSession(http.StatusForbidden)
	policy.revision++
	if !sessions.open(policy, publicReviewerAccount{id: reviewer.ID, incarnation: strings.Repeat("a", 32)}) {
		t.Fatal("disposable stale-incarnation policy did not open for the refusal test")
	}
	if denied := login(reviewer.Email); denied.StatusCode != http.StatusForbidden {
		t.Fatal("reviewer was issued a session for a different incarnation")
	}
}

func TestPublicReviewerLoginUsesSeparateTrustedSourceLimit(t *testing.T) {
	a := new(API)
	var sessions publicReviewerSessions
	var source netip.Addr
	public := a.publicReviewerLogin(&sessions, func(*http.Request) netip.Addr { return source })
	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, publicReviewerNativeLogin, nil)
		req.Header.Set("X-Forwarded-For", "192.0.2.3")
		out := httptest.NewRecorder()
		public.ServeHTTP(out, req)
		return out
	}
	if post().Code != http.StatusNotFound {
		t.Fatal("an untrusted forwarding header supplied the source")
	}
	source = netip.MustParseAddr("192.0.2.4")
	for i := 0; i < 15; i++ {
		if post().Code != http.StatusForbidden {
			t.Fatal("closed policy did not refuse the synthetic attempt")
		}
	}
	if response := post(); response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") == "" {
		t.Fatal("verified source did not receive a bounded retry response")
	}
	if !a.allowed("login:"+source.String(), 15) {
		t.Fatal("a reviewer attempt exhausted the private login budget")
	}
	source = netip.MustParseAddr("192.0.2.5")
	if post().Code != http.StatusForbidden {
		t.Fatal("another trusted source was throttled")
	}
}
