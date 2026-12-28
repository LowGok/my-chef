package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/config"
	"github.com/LowGok/my-chef/internal/email/mailqueue"
	"github.com/LowGok/my-chef/internal/newsletter"
)

func newsletterAPI(t *testing.T) (*API, http.Handler) {
	t.Helper()
	a, _ := testAPI(t)
	keys, err := mailqueue.NewProofKeys("test", map[string][]byte{"test": bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	a.Config.Newsletter = &newsletter.Service{Store: a.Store, Keys: keys, RateKey: bytes.Repeat([]byte{8}, 32), Origin: "https://mychef.dev", ConsentVersion: "newsletter-v1"}
	a.Config.NewsletterSettings = config.Newsletter{Mode: "fixture", ServiceToken: strings.Repeat("s", 64), Origin: "https://mychef.dev", ConsentVersion: "newsletter-v1"}
	a.Config.NewsletterReady = func(context.Context) bool { return true }
	return a, a.Handler(nil)
}

func newsletterCall(h http.Handler, path, body, token, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", origin)
	r.Header.Set("X-MyChef-Newsletter-Source", "192.0.2.23")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestNewsletterHTTPRequiresServiceAndDurableAcknowledgement(t *testing.T) {
	a, h := newsletterAPI(t)
	body := `{"email":"reader@example.test","locale":"en","consentVersion":"newsletter-v1"}`
	for _, attempt := range []struct {
		token, origin string
		want          int
	}{{"bad", "https://mychef.dev", 401}, {strings.Repeat("s", 64), "https://other.test", 403}, {strings.Repeat("s", 64), "https://mychef.dev", 202}} {
		w := newsletterCall(h, "/api/v1/newsletter/subscribe", body, attempt.token, attempt.origin)
		if w.Code != attempt.want {
			t.Fatalf("status %d expected %d: %s", w.Code, attempt.want, w.Body.String())
		}
		for _, secret := range []string{"reader@example.test", strings.Repeat("s", 64), "userID", "isNewsletterOnly"} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("private data in response")
			}
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("capture response is cacheable")
		}
	}
	var jobs int
	if err := a.Store.SQL.QueryRow("SELECT count(*) FROM newsletter_requests").Scan(&jobs); err != nil || jobs != 1 {
		t.Fatal("acknowledgement was not durable", err)
	}
	if worked, err := a.Config.Newsletter.Step(t.Context()); err != nil || !worked {
		t.Fatal("acknowledged request did not process", err)
	}
	w := newsletterCall(h, "/api/v1/newsletter/subscribe", body, strings.Repeat("s", 64), "https://mychef.dev")
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatal("address throttle not applied")
	}
}

func TestNewsletterHTTPRejectsInvalidAndUnavailableRequests(t *testing.T) {
	a, h := newsletterAPI(t)
	for _, body := range []string{`{"email":"real@example.com","locale":"en","consentVersion":"newsletter-v1"}`, `{"email":"a@example.test","locale":"en","consentVersion":"newsletter-v1","userID":"1"}`, strings.Repeat("a", 4097)} {
		w := newsletterCall(h, "/api/v1/newsletter/subscribe", body, strings.Repeat("s", 64), "https://mychef.dev")
		if w.Code != 400 && w.Code != 413 {
			t.Fatalf("invalid request returned %d", w.Code)
		}
	}
	a.Config.NewsletterReady = func(context.Context) bool { return false }
	h = a.Handler(nil)
	w := newsletterCall(h, "/api/v1/newsletter/subscribe", `{}`, strings.Repeat("s", 64), "https://mychef.dev")
	if w.Code != 503 {
		t.Fatalf("unready backend accepted capture: %d", w.Code)
	}
	w = newsletterCall(h, "/api/v1/newsletter/confirm", `{"proof":"bad"}`, strings.Repeat("s", 64), "https://mychef.dev")
	if w.Code != 400 {
		t.Fatalf("invalid proof status %d", w.Code)
	}
	w = newsletterCall(h, "/api/native/v1/newsletter/subscribe", `{}`, strings.Repeat("s", 64), "https://mychef.dev")
	if w.Code != 404 {
		t.Fatal("newsletter route leaked into native namespace")
	}
}

func TestNewsletterReadinessIsOperatorOnlyAndBoolean(t *testing.T) {
	a, _ := newsletterAPI(t)
	a.Config.NewsletterChecks = func(context.Context) map[string]bool {
		return map[string]bool{"storage": true, "identityCompatibility": false}
	}
	h := a.Handler(nil)
	for _, token := range []string{"", strings.Repeat("s", 64)} {
		r := httptest.NewRequest("GET", "/internal/newsletter/readiness", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		want := 401
		if token != "" {
			want = 200
		}
		if w.Code != want {
			t.Fatalf("readiness status %d expected %d", w.Code, want)
		}
		if token != "" && (!strings.Contains(w.Body.String(), `"identityCompatibility":false`) || strings.Contains(w.Body.String(), token)) {
			t.Fatal("unsafe or missing prerequisite result")
		}
	}
}

func TestOrdinaryNewsletterPauseKeepsWithdrawalUsable(t *testing.T) {
	a, _ := newsletterAPI(t)
	h := a.Handler(nil)
	call := func(action, body string) int {
		return newsletterCall(h, "/api/v1/newsletter/"+action, body, a.Config.NewsletterSettings.ServiceToken, a.Config.NewsletterSettings.Origin).Code
	}
	if got := call("subscribe", `{"email":"reader@example.test","locale":"en","consentVersion":"newsletter-v1"}`); got != http.StatusAccepted {
		t.Fatal("capture", got)
	}
	if worked, err := a.Config.Newsletter.Step(t.Context()); err != nil || !worked {
		t.Fatal("process capture", err)
	}
	var row mailqueue.Record
	if err := a.Store.DB.First(&row).Error; err != nil {
		t.Fatal(err)
	}
	fields, _, err := mailqueue.OpenProtected(a.Config.Newsletter.Keys, row, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	act := func(action string) int {
		_, proof, ok := strings.Cut(fields[action], "#")
		if !ok || proof == "" {
			t.Fatal("missing proof", action)
		}
		raw, err := json.Marshal(map[string]string{"proof": proof})
		if err != nil {
			t.Fatal(err)
		}
		return call(action, string(raw))
	}
	a.Config.NewsletterReady = func(context.Context) bool { return false }
	if call("subscribe", "{}") != 503 || act("unsubscribe") != 200 || act("unsubscribe") != 200 || act("confirm") != 400 {
		t.Fatal("pause changed proof authority")
	}
	var status string
	if err := a.Store.SQL.QueryRow("SELECT status FROM newsletter_subscriptions").Scan(&status); err != nil || status != "unsubscribed" {
		t.Fatal("withdrawal lost", err)
	}
}
