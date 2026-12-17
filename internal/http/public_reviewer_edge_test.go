package httpapi

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

func publicReviewerEdgeFixture(t *testing.T) (*publicReviewerAccess, func(map[string]any) string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const issuer, audience, service = "https://mychef-fixture.cloudflareaccess.com", "fixture-reviewer-app", "fixture-site-worker.access"
	now := time.Now()
	access := publicReviewerAccess{
		verifier: oidc.NewVerifier(issuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, &oidc.Config{
			ClientID: audience, SupportedSigningAlgs: []string{oidc.RS256},
		}),
		serviceClientID: service,
	}
	assertion := func(changes map[string]any) string {
		t.Helper()
		claims := map[string]any{
			"iss": issuer, "aud": []string{audience}, "exp": now.Add(time.Minute).Unix(),
			"iat": now.Add(-time.Minute).Unix(), "sub": "", "common_name": service, "type": "app",
		}
		for field, value := range changes {
			if value == nil {
				delete(claims, field)
				continue
			}
			claims[field] = value
		}
		payload, err := json.Marshal(claims)
		if err != nil {
			t.Fatal(err)
		}
		encode := base64.RawURLEncoding.EncodeToString
		unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(payload)
		digest := sha256.Sum256([]byte(unsigned))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return unsigned + "." + encode(signature)
	}
	return &access, assertion
}

func TestPublicReviewerEdgeRequiresExactSignedServiceAndTrustedIP(t *testing.T) {
	access, assertion := publicReviewerEdgeFixture(t)
	validJWT := assertion(nil)
	now := time.Now()
	const address = "192.0.2.12"
	var sessions publicReviewerSessions
	if !sessions.open(publicReviewerPolicy{revision: 1, closesAt: now.Add(time.Minute)}, publicReviewerAccount{id: 1, incarnation: strings.Repeat("a", 32)}) {
		t.Fatal("could not open disposable reviewer policy")
	}
	entry := new(API).publicReviewerEntry(&sessions, access)
	for _, variant := range []struct {
		name, token, source string
		duplicate, allowed  bool
	}{
		{name: "exact service", token: validJWT, source: address, allowed: true},
		{name: "exact service without optional subject", token: assertion(map[string]any{"sub": nil}), source: address, allowed: true},
		{name: "malformed null subject", token: assertion(map[string]any{"sub": json.RawMessage("null")}), source: address},
		{name: "missing assertion", source: address},
		{name: "unsigned caller data", token: "dummy", source: address},
		{name: "wrong audience", token: assertion(map[string]any{"aud": []string{"another-app"}}), source: address},
		{name: "wrong team", token: assertion(map[string]any{"iss": "https://another.cloudflareaccess.com"}), source: address},
		{name: "wrong service", token: assertion(map[string]any{"common_name": "other-worker.access"}), source: address},
		{name: "user token", token: assertion(map[string]any{"sub": "synthetic-user"}), source: address},
		{name: "global token", token: assertion(map[string]any{"type": "org"}), source: address},
		{name: "expired assertion", token: assertion(map[string]any{"exp": now.Add(-time.Second).Unix()}), source: address},
		{name: "future token", token: assertion(map[string]any{"nbf": now.Add(time.Minute).Unix()}), source: address},
		{name: "duplicate address", token: validJWT, source: address, duplicate: true},
		{name: "address list", token: validJWT, source: address + ", 192.0.2.13"},
		{name: "missing address", token: validJWT},
	} {
		t.Run(variant.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, publicReviewerNativeChallenge, nil)
			if variant.token != "" {
				r.Header.Set("Cf-Access-Jwt-Assertion", variant.token)
			}
			if variant.source != "" {
				r.Header.Set(publicReviewerClientIPHeader, variant.source)
			}
			r.Header.Set("X-Forwarded-For", "192.0.2.99")
			if variant.duplicate {
				r.Header.Add(publicReviewerClientIPHeader, "192.0.2.13")
			}
			got := access.clientAddress(r)
			if got.IsValid() != variant.allowed || variant.allowed && got != netip.MustParseAddr(address) {
				t.Fatal("unexpected admission or client identity")
			}
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, r)
			want := http.StatusNotFound
			if variant.allowed {
				want = http.StatusOK
			}
			if response.Code != want {
				t.Fatalf("reviewer challenge returned %d, want %d", response.Code, want)
			}
		})
	}
	status := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Cf-Access-Jwt-Assertion", validJWT)
		r.Header.Set(publicReviewerClientIPHeader, address)
		response := httptest.NewRecorder()
		entry.ServeHTTP(response, r)
		return response
	}
	const policyPath = "/api/native/app/v1/identity-status"
	assertMode := func(response *httptest.ResponseRecorder, mode string) {
		t.Helper()
		var policy struct {
			Active bool   `json:"active"`
			Mode   string `json:"mode"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &policy) != nil || policy.Mode != mode || policy.Active {
			t.Fatal("reviewer policy did not keep ordinary access closed")
		}
	}
	assertMode(status(http.MethodGet, policyPath), "reviewer")
	for _, path := range []string{policyPath + "?", policyPath + "/", "/api/native/preview/v1/identity-status", "/api/v1/newsletter/proof", "/api/v1/session"} {
		if response := status(http.MethodGet, path); response.Code != http.StatusNotFound {
			t.Fatalf("another route reached the public reviewer listener with status %d", response.Code)
		}
	}
	sessions.close()
	assertMode(status(http.MethodGet, policyPath), "closed")
	if response := status(http.MethodPost, publicReviewerNativeChallenge); response.Code != http.StatusForbidden {
		t.Fatal("reviewer challenge was issued after withdrawal")
	}
}

func TestPublicReviewerEdgeRequiresAnExplicitTeamAudienceAndService(t *testing.T) {
	if _, err := newPublicReviewerAccess(t.Context(), "https://bad.example", "fixture-aud", "fixture-service.access"); err == nil {
		t.Fatal("a caller-provided issuer URL was accepted as the team")
	}
	if _, err := newPublicReviewerAccess(t.Context(), "mychef-fixture", "fixture-aud", ""); err == nil {
		t.Fatal("an app without an allowed service identity was accepted")
	}
	if _, err := newPublicReviewerAccess(t.Context(), "mychef-fixture", "fixture-aud", "fixture-service.access"); err != nil {
		t.Fatal("the fixture config could not construct the verifier")
	}
}
