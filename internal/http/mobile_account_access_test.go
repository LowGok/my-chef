package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/config"
	"github.com/LowGok/my-chef/internal/email"
	"github.com/LowGok/my-chef/internal/email/mailqueue"
)

func TestPublicMobileVerificationInbox(t *testing.T) {
	a, _ := testAPI(t)
	ctx, cancel := context.WithCancel(t.Context())
	keys, err := mailqueue.NewProofKeys("fixture", map[string][]byte{"fixture": bytes.Repeat([]byte{6}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	const origin = "https://mychef.dev"
	const address = "restricted@fixture.test"
	manager := &auth.EmailVerification{SignUp: &auth.SignUp{Store: a.Store, Keys: keys, RateKey: bytes.Repeat([]byte{8}, 32), Origin: origin}}
	_, err = a.Auth.Register(ctx, auth.Registration{Email: address, Username: "restricted", Password: "fixture restricted account password", FirstName: "Restricted", LastName: "Fixture"})
	if err != nil {
		t.Fatal(err)
	}
	a.Config.Verification = manager
	a.Config.EmailRateKey = manager.RateKey
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	edge, assertion := publicReviewerEdgeFixture(t)
	entry := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
	jwt := assertion(nil)
	call := func(method, path, body, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, nativeAppPrefix+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.111")
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		entry.ServeHTTP(w, r)
		return w
	}
	login := func(address string) auth.NativeTokens {
		t.Helper()
		anon := nativeReply(t, call("POST", "session", `{"platform":"ios"}`, ""), http.StatusCreated)
		signed := call("POST", "login", `{"email":"`+address+`","password":"fixture restricted account password"}`, anon.AccessToken)
		if !strings.Contains(signed.Body.String(), `"verificationRequired":true`) || !strings.Contains(signed.Body.String(), `"user":null`) {
			t.Fatalf("expected a restricted session, status %d", signed.Code)
		}
		return nativeReply(t, signed, http.StatusOK)
	}
	session := login(address)
	const resend = "email/verification/resend"
	const confirm = "email/verification/confirm"
	if got := call("POST", resend, `{"email":"other@fixture.test"}`, session.AccessToken); got.Code != 400 {
		t.Fatalf("caller-selected address returned %d", got.Code)
	}
	if got := call("POST", resend, "{}", session.AccessToken); got.Code != 202 {
		t.Fatalf("restricted resend returned %d", got.Code)
	}
	capability := bytes.Repeat([]byte{9}, 32)
	inbox := email.NewFixtureInbox(config.FixtureInbox{Origin: origin, CapabilityHash: sha256.Sum256(capability), Expires: time.Now().Add(time.Minute)}, time.Now)
	service := email.NewWithFixtureInbox(email.Queue{Store: a.Store, ProofKeys: keys}, config.Email{Fake: true, From: "fixture@mychef.test", ReplyTo: "help@mychef.test"}, inbox)
	done := make(chan struct{})
	go func() { defer close(done); service.Run(ctx) }()
	defer func() { cancel(); <-done }()
	read := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/fixture/inbox", strings.NewReader(`{"recipient":"restricted@fixture.test"}`))
		req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString(capability))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, req)
		return w
	}
	deadline := time.Now().Add(5 * time.Second)
	reply := read()
	for reply.Code == http.StatusNoContent && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		reply = read()
	}
	var message struct{ Text string }
	if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &message) != nil {
		t.Fatal("fixture received no verification message")
	}
	if read().Code != http.StatusNoContent {
		t.Fatal("fixture returned message twice")
	}
	prefix := origin + "/app/verify-email#"
	for word := range strings.FieldsSeq(message.Text) {
		if proof, ok := strings.CutPrefix(word, prefix); ok && len(proof) == 43 {
			body := `{"proof":"` + proof + `"}`
			if _, err := a.Auth.Register(ctx, auth.Registration{Email: "another@fixture.test", Username: "another", Password: "fixture restricted account password", FirstName: "Other", LastName: "Fixture"}); err != nil {
				t.Fatal(err)
			}
			other := login("another@fixture.test")
			if got := call("POST", confirm, body, other.AccessToken); got.Code != 400 {
				t.Fatalf("different owner got %d", got.Code)
			}
			if got := call("GET", "profile", "", session.AccessToken); got.Code != 403 {
				t.Fatalf("restricted profile returned %d", got.Code)
			}
			if got := call("POST", confirm, body, ""); got.Code != 401 {
				t.Fatalf("unauthenticated proof returned %d", got.Code)
			}
			if got := call("GET", "session", "", session.AccessToken); got.Code != 200 || !strings.Contains(got.Body.String(), `"verificationRequired":true`) {
				t.Fatal("link inspection lifted the restriction")
			}
			next := nativeReply(t, call("POST", confirm, body, session.AccessToken), http.StatusOK)
			if got := call("GET", "profile", "", session.AccessToken); got.Code != 401 {
				t.Fatalf("old session returned %d", got.Code)
			}
			if got := call("GET", "profile", "", next.AccessToken); got.Code != 200 || !strings.Contains(got.Body.String(), address) {
				t.Fatalf("verified owner profile returned %d", got.Code)
			}
			if got := call("POST", confirm, body, next.AccessToken); got.Code < 400 {
				t.Fatal("replay succeeded")
			}
			if got := call("POST", resend, "{}", next.AccessToken); got.Code != 403 {
				t.Fatalf("verified account could request a new proof: %d", got.Code)
			}
			if got := call("POST", "refresh", `{"refreshToken":"`+session.RefreshToken+`"}`, ""); got.Code != 401 {
				t.Fatalf("old refresh returned %d", got.Code)
			}
			return
		}
	}
	t.Fatal("message lacked the exact public confirmation destination")
}

func TestPublicMobileVerificationAdmission(t *testing.T) {
	for _, suffix := range []string{"email/verification/resend", "email/verification/confirm"} {
		for _, sample := range []struct {
			method, path string
			allowed      bool
		}{
			{"POST", nativeAppPrefix + suffix, true},
			{"GET", nativeAppPrefix + suffix, false},
			{"POST", "/api/v1/" + suffix, false},
			{"POST", nativeAppPrefix + suffix + "?", false},
			{"POST", nativeAppPrefix + suffix + "?address=other", false},
			{"POST", nativeAppPrefix + suffix + "/", false},
			{"POST", nativeAppPrefix + "email/change", false},
		} {
			r := httptest.NewRequest(sample.method, sample.path, nil)
			if publicOrdinaryRoute(r) != sample.allowed {
				t.Errorf("unexpected admission for %s %s", sample.method, sample.path)
			}
		}
	}
}
