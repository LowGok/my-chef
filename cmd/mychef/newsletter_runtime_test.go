package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LowGok/my-chef/internal/config"
	"github.com/LowGok/my-chef/internal/email/mailqueue"
	httpapi "github.com/LowGok/my-chef/internal/http"
	"github.com/LowGok/my-chef/internal/newsletter"
	"github.com/LowGok/my-chef/internal/store"
)

func TestNewsletterExecutableReadiness(t *testing.T) {
	settings := config.Newsletter{Mode: "fixture", ServiceToken: "01234567890123456789012345678901", Origin: "https://mychef.dev", ConsentVersion: "newsletter-v1", Contact: "preview@example.test", PendingDays: config.NewsletterRetention{Days: 7}, WithdrawnDays: config.NewsletterRetention{Days: 30}, OperationsReady: true, CollectionEnabled: true}
	if !newsletterReady(settings, true, true, true, false) {
		t.Fatal("fixture did not become ready")
	}
	settings.PendingDays = config.NewsletterRetention{NoExpiry: true}
	settings.WithdrawnDays = config.NewsletterRetention{NoExpiry: true}
	if !newsletterReady(settings, true, true, true, false) {
		t.Fatal("explicit no-expiry fixture did not become ready")
	}
	for _, input := range []struct{ storage, email, keys, failed bool }{{false, true, true, false}, {true, false, true, false}, {true, true, false, false}, {true, true, true, true}} {
		if newsletterReady(settings, input.storage, input.email, input.keys, input.failed) {
			t.Fatal("unavailable prerequisite accepted")
		}
	}
	settings.Mode = "enabled"
	if newsletterReady(settings, true, true, true, false) {
		t.Fatal("unbound app accepted enabled capture")
	}
}

// Use enabled-mode registration on a migrated pair. Delivery is a local
// readiness double. Only the durable request queue is allowed to change.
func TestOrdinaryNewsletterCapture(t *testing.T) {
	ctx := t.Context()
	s, j := runtimeDatabase(t)
	root := bytes.Repeat([]byte{8}, 32)
	key, err := store.DeriveNewsletterIdentityKey(root)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := mailqueue.NewProofKeys("fixture", map[string][]byte{"fixture": bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	none := config.NewsletterRetention{NoExpiry: true}
	base := config.Newsletter{Mode: "enabled", ServiceToken: strings.Repeat("s", 64), Origin: "https://mychef.dev", ConsentVersion: "newsletter-v1", Contact: "local@example.test", PendingDays: none, WithdrawnDays: none, OperationsReady: true, CollectionEnabled: true}
	n := &newsletter.Service{Store: s, Lifecycle: j, Keys: keys, RateKey: root, Origin: base.Origin, ConsentVersion: base.ConsentVersion}
	healthy := true
	failed := false
	delivery := true
	handler := func(settings config.Newsletter) http.Handler {
		health := newAppNewsletterHealth(settings, n,
			func(context.Context) bool { return healthy },
			func(context.Context) bool { return delivery },
			func() bool { return failed })
		return httpapi.New(s, nil, httpapi.Config{Newsletter: n, NewsletterSettings: settings, NewsletterReady: health.ready, NewsletterChecks: health.checks, Lifecycle: j}, nil).Handler(nil)
	}
	check := func(t *testing.T, settings config.Newsletter, want bool) {
		t.Helper()
		h := handler(settings)
		call := func(method, path, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+settings.ServiceToken)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", settings.Origin)
			r.Header.Set("X-MyChef-Newsletter-Source", "192.0.2.61")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
		var queued int
		if err := s.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM newsletter_requests").Scan(&queued); err != nil {
			t.Fatal(err)
		}
		op := call("GET", "/internal/newsletter/readiness", "")
		var report struct {
			Ready  bool
			Checks map[string]bool
		}
		if op.Code != http.StatusOK || json.Unmarshal(op.Body.Bytes(), &report) != nil || len(report.Checks) == 0 || report.Ready != want {
			t.Errorf("operator result: status %d, ready %t, checks %v", op.Code, report.Ready, report.Checks)
		}
		if strings.Contains(op.Body.String(), settings.ServiceToken) {
			t.Fatal("operator response leaked service authority")
		}
		got := call("POST", "/api/v1/newsletter/subscribe", `{"email":"isolated@example.test","locale":"en","consentVersion":"newsletter-v1"}`)
		expected := http.StatusServiceUnavailable
		if want {
			expected = http.StatusAccepted
			queued++
		}
		if got.Code != expected {
			t.Errorf("collection HTTP %d, want %d", got.Code, expected)
		}
		var actual int
		if err := s.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM newsletter_requests").Scan(&actual); err != nil || actual != queued {
			t.Fatal("unexpected capture count", actual, queued, err)
		}
	}
	t.Run("unbound", func(t *testing.T) { check(t, base, false) })
	if err := j.BackfillNewsletterIdentities(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := j.CleanupNewsletterFiles(ctx); err != nil {
		t.Fatal(err)
	}
	if err := j.ValidateNewsletterIdentities(ctx); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"paused", "disabled", "operations", "contact", "consent", "retention", "namespace", "worker", "storage", "delivery", "proofs", "rate", "journal", "cleanup", "mismatch"} {
		t.Run(stage, func(t *testing.T) {
			settings := base
			defer func() {
				healthy = true
				failed = false
				delivery = true
				n.Keys = keys
				n.RateKey = root
				n.Lifecycle = j
			}()
			switch stage {
			case "namespace":
				if _, err := s.SQL.ExecContext(ctx, "UPDATE newsletter_identity_namespace SET key_id=? WHERE singleton=1", strings.Repeat("0", 64)); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := s.SQL.ExecContext(ctx, "UPDATE newsletter_identity_namespace SET key_id=? WHERE singleton=1", key.ID()); err != nil {
						t.Fatal(err)
					}
				}()
			case "disabled":
				settings.Mode = "disabled"
			case "consent":
				settings.ConsentVersion = ""
			case "paused":
				settings.CollectionEnabled = false
			case "operations":
				settings.OperationsReady = false
			case "contact":
				settings.Contact = ""
			case "retention":
				settings.PendingDays = config.NewsletterRetention{}
			case "worker":
				failed = true
			case "storage":
				healthy = false
			case "delivery":
				delivery = false
			case "proofs":
				n.Keys = nil
			case "rate":
				n.RateKey = nil
			case "journal":
				n.Lifecycle = nil
			case "cleanup":
				if _, err := s.SQL.ExecContext(ctx, "UPDATE newsletter_identity_namespace SET physical_cleanup_pending=1"); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := j.CleanupNewsletterFiles(ctx); err != nil {
						t.Fatal(err)
					}
				}()
			case "mismatch":
				n.RateKey = bytes.Repeat([]byte{9}, 32)
			}
			check(t, settings, false)
		})
	}
	t.Run("compatible", func(t *testing.T) { check(t, base, true) })
	var mail int
	if err := s.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM email_outbox").Scan(&mail); err != nil || mail != 0 {
		t.Fatal("readiness check or capture sent mail", err)
	}
}
