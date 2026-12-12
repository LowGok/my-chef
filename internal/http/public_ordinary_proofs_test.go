package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/email/mailqueue"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicOrdinaryEnrollmentAndRecoveryProveSameOriginAndRevision(t *testing.T) {
	a, _ := testAPI(t)
	keys, err := mailqueue.NewProofKeys("fixture", map[string][]byte{"fixture": bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	a.Config.EmailRateKey = bytes.Repeat([]byte{8}, 32)
	a.Config.SignUp = &auth.SignUp{Store: a.Store, Keys: keys, RateKey: a.Config.EmailRateKey, Origin: a.Config.Origin}
	a.Config.Recovery = &auth.Recovery{SignUp: a.Config.SignUp, Work: &store.RecoveryWork{}}
	private := a.Handler(nil)
	edge, assertion := publicReviewerEdgeFixture(t)
	server := httptest.NewTLSServer(a.publicReviewerEntry(&publicReviewerSessions{}, edge))
	t.Cleanup(server.Close)
	jwt := assertion(nil)

	policy := func(expected int64, active bool) {
		t.Helper()
		if _, err := a.Store.SetPublicNativeIdentityPolicy(t.Context(), expected, active, 0, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var cookie *http.Cookie
	public := func(method, path, body string, status int) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Host = "mychef.dev"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", publicReviewerOrigin)
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.19")
		if cookie != nil {
			r.AddCookie(cookie)
			r.Header.Set("X-CSRF-Token", auth.CSRF(cookie.Value))
		}
		response, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != status {
			t.Fatalf("%s %s returned %d, want %d", method, path, response.StatusCode, status)
		}
		for _, next := range response.Cookies() {
			if next.Name == publicBrowserSessionCookie {
				cookie = next
			}
		}
	}
	post := func(path, body string, status int) {
		public(http.MethodPost, path, body, status)
	}
	proof := func(template, path string) string {
		t.Helper()
		var row mailqueue.Record
		if err := a.Store.DB.Where("template = ?", template).Order("id DESC").First(&row).Error; err != nil {
			t.Fatal(err)
		}
		fields, _, err := mailqueue.OpenProtected(keys, row, time.Now(), false)
		if err != nil {
			t.Fatal(err)
		}
		link, err := url.Parse(fields["link"])
		if err != nil || link.Scheme != "https" || link.Host != "mychef.dev" ||
			link.Path != path || link.Fragment == "" || link.RawQuery != "" {
			t.Fatal("proof link escaped the public origin")
		}
		return link.Fragment
	}
	encode := func(fields map[string]string) string {
		t.Helper()
		result, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(result)
	}

	policy(0, true)
	public(http.MethodGet, "/api/v1/session", "", http.StatusOK)
	const email = "enrollment@example.test"
	const oldPassword = "fixture enrollment password"
	const newPassword = "fixture password after recovery"
	post("/api/v1/register", `{"email":"enrollment@example.test","username":"enrollment","firstName":"Ordinary","lastName":"Fixture"}`, http.StatusAccepted)
	if progressed, err := a.Config.SignUp.Step(t.Context()); !progressed || err != nil {
		t.Fatal("fixture signup worker failed", err)
	}
	signupProof := proof(mailqueue.SignUpProofTemplate, "/app/signup")
	signup := encode(map[string]string{"proof": signupProof, "username": "enrollment", "firstName": "Ordinary", "lastName": "Fixture", "password": oldPassword})
	privateToken, err := a.Auth.Rotate(t.Context(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if w := call(private, http.MethodPost, "/api/v1/signup/complete", signup, privateToken, auth.CSRF(privateToken), a.Config.Origin); w.Code != http.StatusBadRequest {
		t.Fatalf("private signup accepted a public proof: %d", w.Code)
	}
	post("/api/v1/signup/complete", signup, http.StatusCreated)
	post("/api/v1/signup/complete", signup, http.StatusBadRequest)
	login := func(password string, status int) {
		post("/api/v1/login", encode(map[string]string{"email": email, "password": password}), status)
	}
	login(oldPassword, http.StatusOK)
	post("/api/v1/logout", "", http.StatusNoContent)
	public(http.MethodGet, "/api/v1/session", "", http.StatusOK)

	requestRecovery := func() string {
		post(requestRecoveryPath, encode(map[string]string{"email": email}), http.StatusAccepted)
		if progressed, err := a.Config.Recovery.Step(t.Context()); !progressed || err != nil {
			t.Fatal("fixture recovery worker failed", err)
		}
		return proof(mailqueue.RecoveryProofTemplate, "/app/reset-password")
	}
	recovery := func(token string) string {
		return encode(map[string]string{"proof": token, "password": newPassword})
	}
	oldProof := requestRecovery()
	policy(1, false)
	public(http.MethodGet, "/api/v1/session", "", http.StatusNotFound)
	policy(2, true)
	public(http.MethodGet, "/api/v1/session", "", http.StatusOK)
	post(completeRecoveryPath, recovery(oldProof), http.StatusBadRequest)
	validProof := requestRecovery()
	if w := call(private, http.MethodPost, completeRecoveryPath, recovery(validProof), privateToken, auth.CSRF(privateToken), a.Config.Origin); w.Code != http.StatusBadRequest {
		t.Fatalf("private recovery accepted a public proof: %d", w.Code)
	}
	post(completeRecoveryPath, recovery(validProof), http.StatusOK)
	post(completeRecoveryPath, recovery(validProof), http.StatusBadRequest)
	login(oldPassword, http.StatusUnauthorized)
	login(newPassword, http.StatusOK)
	post("/api/v1/logout", "", http.StatusNoContent)
	public(http.MethodGet, "/api/v1/session", "", http.StatusOK)
	post("/api/v1/register", `{"email":"withdrawn@example.test","username":"withdrawn","firstName":"Withdrawn","lastName":"Fixture"}`, http.StatusAccepted)
	post(requestRecoveryPath, encode(map[string]string{"email": email}), http.StatusAccepted)
	var before, after int64
	delivery := a.Store.DB.Model(&mailqueue.Record{}).Where("template IN ?", []string{mailqueue.SignUpProofTemplate, mailqueue.RecoveryProofTemplate})
	if err := delivery.Count(&before).Error; err != nil {
		t.Fatal(err)
	}
	policy(3, false)
	if progressed, err := a.Config.SignUp.Step(t.Context()); !progressed || err != nil {
		t.Fatal("withdrawn signup job was not retired", err)
	}
	if progressed, err := a.Config.Recovery.Step(t.Context()); !progressed || err != nil {
		t.Fatal("withdrawn recovery job was not retired", err)
	}
	if err := delivery.Count(&after).Error; err != nil || after != before {
		t.Fatal("withdrawn proof requests created delivery jobs")
	}
}
