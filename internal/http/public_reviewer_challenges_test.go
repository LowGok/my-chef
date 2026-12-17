package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

func reviewerFixtureRequest(path, origin, proof string, cookie *http.Cookie) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "https://mychef.dev"+path, nil)
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if proof != "" {
		r.Header.Set(publicReviewerProofHeader, proof)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	return r
}

func issueReviewerFixture(t *testing.T, gate *publicReviewerChallenges, path, origin string, policy publicReviewerPolicy, now time.Time) (string, *http.Cookie, time.Time) {
	t.Helper()
	w := httptest.NewRecorder()
	gate.issue(w, reviewerFixtureRequest(path, origin, "", nil), policy, now)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("challenge returned status %d", w.Code)
	}
	var body struct {
		Proof     string    `json:"proof"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Proof) != 43 || !body.ExpiresAt.After(now) {
		t.Fatal("challenge did not return a bounded proof")
	}
	cookies := w.Result().Cookies()
	if len(cookies) == 0 {
		return body.Proof, nil, body.ExpiresAt
	}
	if len(cookies) != 1 {
		t.Fatal("unexpected cookie count")
	}
	return body.Proof, cookies[0], body.ExpiresAt
}

func TestPublicReviewerBrowserProofRequiresSameOriginAndSeparateCookie(t *testing.T) {
	var gate publicReviewerChallenges
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	policy := publicReviewerPolicy{revision: 7, closesAt: now.Add(time.Hour)}
	gate.reset(policy.revision)
	proof, cookie, _ := issueReviewerFixture(t, &gate, publicReviewerBrowserChallenge, publicReviewerOrigin, policy, now)
	if cookie == nil || cookie.Name != publicReviewerCookie || cookie.Value == proof || cookie.Domain != "" || cookie.Path != "/" || !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("browser proof is not separate from a secure host-only cookie")
	}
	otherProof, otherCookie, _ := issueReviewerFixture(t, &gate, publicReviewerBrowserChallenge, publicReviewerOrigin, policy, now)
	wrong := []*http.Request{
		reviewerFixtureRequest(publicReviewerBrowserLogin, "https://example.test", proof, cookie),
		reviewerFixtureRequest(publicReviewerBrowserLogin, "", proof, cookie),
		reviewerFixtureRequest(publicReviewerBrowserLogin, publicReviewerOrigin, "", cookie),
		reviewerFixtureRequest(publicReviewerBrowserLogin, publicReviewerOrigin, proof, nil),
		reviewerFixtureRequest(publicReviewerBrowserLogin, publicReviewerOrigin, proof, otherCookie),
		reviewerFixtureRequest(publicReviewerBrowserLogin, publicReviewerOrigin, otherProof, cookie),
		reviewerFixtureRequest(publicReviewerBrowserLogin+"?", publicReviewerOrigin, proof, cookie),
		reviewerFixtureRequest(publicReviewerNativeLogin, "", cookie.Value, nil),
	}
	duplicate := reviewerFixtureRequest(publicReviewerBrowserLogin, publicReviewerOrigin, proof, cookie)
	duplicate.AddCookie(otherCookie)
	wrong = append(wrong, duplicate)
	duplicateOrigin := reviewerFixtureRequest(publicReviewerBrowserLogin, publicReviewerOrigin, proof, cookie)
	duplicateOrigin.Header.Add("Origin", publicReviewerOrigin)
	wrong = append(wrong, duplicateOrigin)
	for i, r := range wrong {
		if gate.consume(r, policy, now) {
			t.Fatalf("invalid browser check %d consumed a proof", i)
		}
	}
	valid := reviewerFixtureRequest(publicReviewerBrowserLogin, publicReviewerOrigin, proof, cookie)
	if !gate.consume(valid, policy, now) || gate.consume(valid, policy, now) {
		t.Fatal("browser challenge did not consume exactly once")
	}
}

func TestPublicReviewerNativeProofIsBoundToRevisionExpiryAndInstance(t *testing.T) {
	var gate publicReviewerChallenges
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	policy := publicReviewerPolicy{revision: 1, closesAt: now.Add(30 * time.Second)}
	gate.reset(policy.revision)
	proof, cookie, expiry := issueReviewerFixture(t, &gate, publicReviewerNativeChallenge, "", policy, now)
	if cookie != nil || !expiry.Equal(policy.closesAt) {
		t.Fatal("native challenge set a cookie or exceeded the policy window")
	}
	r := reviewerFixtureRequest(publicReviewerNativeLogin, "", proof, nil)
	var restarted publicReviewerChallenges
	if restarted.consume(r, policy, now) || gate.consume(r, publicReviewerPolicy{}, now) ||
		gate.consume(r, publicReviewerPolicy{revision: 2, closesAt: policy.closesAt}, now) {
		t.Fatal("challenge survived restart, reviewer closure or policy replacement")
	}
	if gate.consume(reviewerFixtureRequest(publicReviewerNativeLogin, publicReviewerOrigin, proof, nil), policy, now) ||
		gate.consume(reviewerFixtureRequest(publicReviewerNativeLogin, "", proof, &http.Cookie{Name: "app_session", Value: "fixture"}), policy, now) {
		t.Fatal("native login accepted browser credentials or origin")
	}
	if gate.consume(r, policy, expiry) {
		t.Fatal("challenge remained usable at expiry")
	}
}

func TestPublicReviewerNativeProofHasOneConcurrentConsumer(t *testing.T) {
	var gate publicReviewerChallenges
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	policy := publicReviewerPolicy{revision: 1, closesAt: now.Add(time.Hour)}
	gate.reset(policy.revision)
	proof, _, expiry := issueReviewerFixture(t, &gate, publicReviewerNativeChallenge, "", policy, now)
	if !expiry.Equal(now.Add(publicReviewerChallengeTTL)) {
		t.Fatal("challenge has no independent lifetime bound")
	}
	const clients = 16
	var workers sync.WaitGroup
	results := make(chan bool, clients)
	for range clients {
		workers.Go(func() {
			results <- gate.consume(reviewerFixtureRequest(publicReviewerNativeLogin, "", proof, nil), policy, now)
		})
	}
	workers.Wait()
	close(results)
	accepted := 0
	for valid := range results {
		if valid {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d concurrent challenge consumers", accepted)
	}
}

func TestPublicReviewerChallengeRefusesClosedGateAndStopsAtBound(t *testing.T) {
	var gate publicReviewerChallenges
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	policy := publicReviewerPolicy{revision: 1, closesAt: now.Add(time.Hour)}
	gate.reset(policy.revision)
	for _, tc := range []struct {
		path, origin string
		policy       publicReviewerPolicy
	}{
		{publicReviewerNativeChallenge, "", publicReviewerPolicy{}},
		{publicReviewerNativeChallenge, publicReviewerOrigin, policy},
		{publicReviewerBrowserChallenge, "https://example.test", policy},
		{publicReviewerBrowserChallenge + "/", publicReviewerOrigin, policy},
		{publicReviewerBrowserLogin, publicReviewerOrigin, policy},
	} {
		w := httptest.NewRecorder()
		gate.issue(w, reviewerFixtureRequest(tc.path, tc.origin, "", nil), tc.policy, now)
		if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), `"proof"`) {
			t.Fatal("closed or unexpected ingress issued a proof")
		}
	}
	for range maxPublicReviewerChallengesPerClient {
		issueReviewerFixture(t, &gate, publicReviewerNativeChallenge, "", policy, now)
	}
	w := httptest.NewRecorder()
	gate.issue(w, reviewerFixtureRequest(publicReviewerNativeChallenge, "", "", nil), policy, now)
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), `"proof"`) {
		t.Fatal("full challenge store needs to fail closed")
	}
	issueReviewerFixture(t, &gate, publicReviewerNativeChallenge, "", policy, now.Add(publicReviewerChallengeTTL))
}

func TestPublicReviewerTLSChallengeCanOnlyReachCredentialCheckOnce(t *testing.T) {
	var gate publicReviewerChallenges
	now := time.Now().UTC()
	policy := publicReviewerPolicy{revision: 9, closesAt: now.Add(time.Minute)}
	gate.reset(policy.revision)
	closed := make(chan struct{})
	checked := make(chan publicReviewerPolicy, 1)
	h := gate.handler(func(*http.Request) publicReviewerPolicy {
		select {
		case <-closed:
			return publicReviewerPolicy{}
		default:
			return policy
		}
	}, func(w http.ResponseWriter, _ *http.Request, current publicReviewerPolicy) {
		select {
		case checked <- current:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusConflict)
		}
	})
	s := httptest.NewTLSServer(h)
	defer s.Close()
	post := func(path, proof string) *http.Response {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, s.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if proof != "" {
			r.Header.Set(publicReviewerProofHeader, proof)
		}
		resp, err := s.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	challenge := post(publicReviewerNativeChallenge, "")
	var payload struct{ Proof string }
	if challenge.StatusCode != http.StatusOK || len(challenge.Cookies()) != 0 || json.NewDecoder(challenge.Body).Decode(&payload) != nil {
		t.Fatal("TLS challenge did not return a native proof")
	}
	if got := post("/api/native/app/v1/profile", payload.Proof).StatusCode; got != http.StatusNotFound {
		t.Fatalf("unrelated app route returned %d", got)
	}
	if got := post(publicReviewerNativeLogin, payload.Proof); got.StatusCode != http.StatusNoContent || len(got.Cookies()) != 0 {
		t.Fatal("valid proof did not reach the synthetic credential check")
	}
	if got := post(publicReviewerNativeLogin, payload.Proof).StatusCode; got != http.StatusForbidden {
		t.Fatalf("replayed proof returned %d", got)
	}
	select {
	case current := <-checked:
		if current != policy {
			t.Fatal("credential check received a different policy")
		}
	default:
		t.Fatal("no credential check ran")
	}
	close(closed)
	if got := post(publicReviewerNativeChallenge, ""); got.StatusCode != http.StatusForbidden || len(got.Cookies()) != 0 {
		t.Fatal("the closed TLS listener admitted a challenge")
	}
}

func TestPublicReviewerChallengeSourceAndPolicySlots(t *testing.T) {
	var gate publicReviewerChallenges
	now := time.Now().UTC()
	policy := publicReviewerPolicy{revision: 1, closesAt: now.Add(time.Minute)}
	gate.reset(1)
	first := netip.MustParseAddr("192.0.2.21")
	second := netip.MustParseAddr("192.0.2.22")
	request := func(path, origin, proof string, source netip.Addr) *http.Request {
		r := reviewerFixtureRequest(path, origin, proof, nil)
		return r.WithContext(context.WithValue(r.Context(), reviewerSourceKey{}, source))
	}
	var proof struct{ Proof string }
	for range maxPublicReviewerChallengesPerClient {
		w := httptest.NewRecorder()
		gate.issue(w, request(publicReviewerNativeChallenge, "", "", first), policy, now)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &proof) != nil {
			t.Fatal("known source could not fill its own slots")
		}
	}
	for _, tc := range []struct {
		path, origin string
		source       netip.Addr
		want         int
	}{
		{publicReviewerNativeChallenge, "", first, http.StatusServiceUnavailable},
		{publicReviewerNativeChallenge, "", second, http.StatusOK},
		{publicReviewerBrowserChallenge, publicReviewerOrigin, first, http.StatusOK},
	} {
		w := httptest.NewRecorder()
		gate.issue(w, request(tc.path, tc.origin, "", tc.source), policy, now)
		if w.Code != tc.want {
			t.Fatalf("scope %s returned %d, want %d", tc.path, w.Code, tc.want)
		}
	}
	if gate.consume(request(publicReviewerNativeLogin, "", proof.Proof, second), policy, now) ||
		!gate.consume(request(publicReviewerNativeLogin, "", proof.Proof, first), policy, now) {
		t.Fatal("proof was not bound to the trusted source")
	}
	gate.reset(0)
	gate.reset(2)
	w := httptest.NewRecorder()
	gate.issue(w, request(publicReviewerNativeChallenge, "", "", first), policy, now)
	if w.Code != http.StatusServiceUnavailable || len(gate.entries) != 0 {
		t.Fatal("old permit could add challenges after reopening")
	}
	policy.revision = 2
	w = httptest.NewRecorder()
	gate.issue(w, request(publicReviewerNativeChallenge, "", "", first), policy, now)
	if w.Code != http.StatusOK {
		t.Fatal("fresh permit could not issue a challenge")
	}
}
