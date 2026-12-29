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
	user, err := a.Auth.Register(ctx, auth.Registration{Email: address, Username: "restricted", Password: "fixture restricted account password", FirstName: "Restricted", LastName: "Fixture"})
	if err != nil {
		t.Fatal(err)
	}
	token, err := a.Auth.Rotate(ctx, &user.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	session, err := a.Auth.NativeBind(ctx, token, "ios", "")
	if err != nil {
		t.Fatal(err)
	}
	if wait, err := manager.Resend(ctx, user.ID, session.AccessToken, "192.0.2.111"); err != nil || wait != 0 {
		t.Fatal("could not request verification")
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
			if _, _, err := manager.Confirm(ctx, user.ID, session.AccessToken, proof); err != nil {
				t.Fatal("delivered proof failed")
			}
			return
		}
	}
	t.Fatal("message lacked the exact public confirmation destination")
}

func TestPublicMobileVerificationEdgeBaseline(t *testing.T) {
	for _, suffix := range []string{"email/verification/resend", "email/verification/confirm"} {
		r := httptest.NewRequest(http.MethodPost, nativeAppPrefix+suffix, nil)
		if publicOrdinaryRoute(r) {
			t.Errorf("unexpected public admission for POST %s", suffix)
		}
	}
}
