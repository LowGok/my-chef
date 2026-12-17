package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/config"
	httpapi "github.com/LowGok/my-chef/internal/http"
	"github.com/LowGok/my-chef/internal/store"
)

func subscriberTestJSON(t *testing.T, data any) []byte {
	t.Helper()
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func subscriberTestSettings(t *testing.T) publicSubscriberSettings {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	var settings publicSubscriberSettings
	settings.Environment = "production"
	settings.App = "dev.mychef.app"
	settings.Apple.AppRecord = 6838474400
	settings.Apple.Issuer = "12345678-9abc-4def-8123-56789abcdef0"
	settings.Apple.KeyID = "PUBLICKEY1"
	settings.Apple.Group = "123456789"
	settings.Apple.Monthly = "app.public.month"
	settings.Apple.Annual = "app.public.year"
	settings.Apple.PrivateKey = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	settings.Play.Product = "app.public.premium"
	settings.Play.Monthly = "month"
	settings.Play.Annual = "year"
	settings.Play.TokenFile = filepath.Join(t.TempDir(), "publisher-token.json")
	inboxKey := sha256.Sum256([]byte("disposable public inbox fixture"))
	settings.Play.InboxKey = base64.StdEncoding.EncodeToString(inboxKey[:])
	return settings
}

func subscriberTestFile(t *testing.T, data []byte) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "subscriber.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	return path, hex.EncodeToString(digest[:])
}

func TestPublicSubscriberRuntimeStaysDisabledByDefault(t *testing.T) {
	binding, err := startPublicSubscriberRuntime(t.Context(), nil, nil, nil)
	if err != nil || binding != nil {
		t.Fatalf("unconfigured startup created a subscriber runtime: %v", err)
	}
	settings, err := loadPublicSubscriberStores("", "", config.PublicReviewerIngress{})
	if err != nil || settings != nil {
		t.Fatalf("unconfigured startup loaded provider settings: %v", err)
	}
}

func TestPublicSubscriberRuntimeRequiresExactPublicStoreSettings(t *testing.T) {
	settings := subscriberTestSettings(t)
	data := subscriberTestJSON(t, settings)
	path, pin := subscriberTestFile(t, data)
	entry := config.PublicReviewerIngress{Addr: "127.0.0.1:18383", AccessTeam: "example-team", AccessAudience: "public-edge", AccessServiceID: "edge-service"}
	stores, err := loadPublicSubscriberStores(path, pin, entry)
	if err != nil || len(stores) != 2 {
		t.Fatalf("load subscriber providers: %v", err)
	}
	for _, platform := range []billing.Store{billing.Apple, billing.Play} {
		if seller := stores[platform]; seller.Provider == nil || len(seller.Offers) != 2 || seller.Offers[0].App != "dev.mychef.app" || seller.Offers[0].Environment != billing.Production {
			t.Fatalf("public offer missing for %s", platform)
		}
	}
	if _, err := loadPublicSubscriberStores(path, pin, config.PublicReviewerIngress{}); err == nil {
		t.Fatal("subscriber settings accepted without a dedicated public ingress")
	}
	if _, err := loadPublicSubscriberStores(path, strings.Repeat("0", 64), entry); err == nil {
		t.Fatal("configuration accepted with wrong approval digest")
	}
	originalKey := settings.Play.InboxKey
	for _, invalid := range []string{"", base64.StdEncoding.EncodeToString(make([]byte, 32)), originalKey + "\n"} {
		settings.Play.InboxKey = invalid
		bad, badPin := subscriberTestFile(t, subscriberTestJSON(t, settings))
		if _, err := loadPublicSubscriberStores(bad, badPin, entry); err == nil {
			t.Fatal("an absent, zero or noncanonical Play inbox key was accepted")
		}
	}
	wrongKey := sha256.Sum256([]byte("different disposable public inbox fixture"))
	settings.Play.InboxKey = base64.StdEncoding.EncodeToString(wrongKey[:])
	wrongPath, _ := subscriberTestFile(t, subscriberTestJSON(t, settings))
	if _, err := loadPublicSubscriberStores(wrongPath, pin, entry); err == nil {
		t.Fatal("a substituted Play key was accepted under the previous approved settings hash")
	}
	settings.Play.InboxKey = originalKey
	settings.App = "com.gkldevelopment.mychef.preview"
	bad, badPin := subscriberTestFile(t, subscriberTestJSON(t, settings))
	if _, err := loadPublicSubscriberStores(bad, badPin, entry); err == nil {
		t.Fatal("Preview settings accepted into public subscriber ingress")
	}
	alias := filepath.Join(t.TempDir(), "alias.json")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPublicSubscriberStores(alias, pin, entry); err == nil {
		t.Fatal("symlink accepted for protected settings")
	}
}

func TestPublicPlayCheckoutRuntimeRequiresExactProtectedBinding(t *testing.T) {
	settings := subscriberTestSettings(t)
	entry := config.PublicReviewerIngress{Addr: "127.0.0.1:18383", AccessTeam: "example-team", AccessAudience: "public-edge", AccessServiceID: "edge-service"}
	load := func(t *testing.T) *httpapi.PublicPlayCheckout {
		t.Helper()
		path, pin := subscriberTestFile(t, subscriberTestJSON(t, settings))
		sellers, err := loadPublicSubscriberStores(path, pin, entry)
		if err != nil {
			t.Fatal("load subscriber providers:", err)
		}
		return sellers[billing.Play].PlayCheckout
	}
	if checkout := load(t); checkout != nil {
		t.Fatal("restore-only configuration enabled the checkout binding")
	}
	cert := sha256.Sum256([]byte("disposable Play app signing certificate"))
	scope := sha256.Sum256([]byte("disposable approved Play build and receipt scope"))
	valid := publicPlayCheckoutSettings{
		Revision: 7, VersionCode: 23, ProjectNumber: 123456789,
		Scope: hex.EncodeToString(scope[:]), Certificates: []string{hex.EncodeToString(cert[:])},
		TokenFile: filepath.Join(t.TempDir(), "integrity-token.json"),
	}
	settings.Play.Checkout = subscriberTestJSON(t, valid)
	checkout := load(t)
	if checkout == nil || checkout.Integrity == nil || checkout.StatusCache == nil ||
		checkout.StatusCache.Current() != nil || checkout.CloudProjectNumber != valid.ProjectNumber || checkout.Revision != valid.Revision {
		t.Fatal("the exact opt-in binding did not load in its closed initial state")
	}

	for name, change := range map[string]func(*publicPlayCheckoutSettings){
		"unknown version":      func(cfg *publicPlayCheckoutSettings) { cfg.VersionCode = 0 },
		"invalid project":      func(cfg *publicPlayCheckoutSettings) { cfg.ProjectNumber = 0 },
		"invalid revision":     func(cfg *publicPlayCheckoutSettings) { cfg.Revision = 0 },
		"zero scope":           func(cfg *publicPlayCheckoutSettings) { cfg.Scope = strings.Repeat("0", 64) },
		"uncanonical scope":    func(cfg *publicPlayCheckoutSettings) { cfg.Scope = strings.ToUpper(cfg.Scope) },
		"missing certificates": func(cfg *publicPlayCheckoutSettings) { cfg.Certificates = nil },
		"duplicate certificates": func(cfg *publicPlayCheckoutSettings) {
			cfg.Certificates = []string{cfg.Certificates[0], cfg.Certificates[0]}
		},
		"publisher alias": func(cfg *publicPlayCheckoutSettings) { cfg.TokenFile = settings.Play.TokenFile },
		"relative token":  func(cfg *publicPlayCheckoutSettings) { cfg.TokenFile = "integrity-token.json" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := valid
			change(&bad)
			settings.Play.Checkout = subscriberTestJSON(t, bad)
			path, pin := subscriberTestFile(t, subscriberTestJSON(t, settings))
			sellers, err := loadPublicSubscriberStores(path, pin, entry)
			if !errors.Is(err, errPublicPlayCheckoutConfig) || sellers[billing.Play].PlayCheckout != nil ||
				sellers[billing.Play].Provider == nil || sellers[billing.Apple].Provider == nil {
				t.Fatal("an invalid checkout affected the closed gate or subscription recovery")
			}
		})
	}

	t.Run("unknown checkout field", func(t *testing.T) {
		settings.Play.Checkout = []byte(`{"checkout_enabled":true}`)
		path, pin := subscriberTestFile(t, subscriberTestJSON(t, settings))
		sellers, err := loadPublicSubscriberStores(path, pin, entry)
		if !errors.Is(err, errPublicPlayCheckoutConfig) || sellers[billing.Play].PlayCheckout != nil ||
			sellers[billing.Play].Provider == nil || sellers[billing.Apple].Provider == nil {
			t.Fatal("an unknown checkout input affected subscription recovery")
		}
	})
	t.Run("alias through existing provider parent", func(t *testing.T) {
		settings.Play.Checkout = subscriberTestJSON(t, valid)
		link := filepath.Join(t.TempDir(), "publisher-parent")
		if err := os.Symlink(filepath.Dir(valid.TokenFile), link); err != nil {
			t.Fatal(err)
		}
		settings.Play.TokenFile = filepath.Join(link, filepath.Base(valid.TokenFile))
		path, pin := subscriberTestFile(t, subscriberTestJSON(t, settings))
		sellers, err := loadPublicSubscriberStores(path, pin, entry)
		if !errors.Is(err, errPublicPlayCheckoutConfig) || sellers[billing.Play].PlayCheckout != nil ||
			sellers[billing.Play].Provider == nil || sellers[billing.Apple].Provider == nil {
			t.Fatal("aliased Play credentials were accepted or recovery was lost")
		}
	})
}

func TestPublicSubscriberRuntimeRequiresMigratedBoundJournal(t *testing.T) {
	ctx := t.Context()
	primary, err := store.Open(filepath.Join(t.TempDir(), "app.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = primary.Close() })
	if err := primary.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	journalPath := primary.Path + ".lifecycle"
	initial, err := primary.InitializeLifecycleJournal(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	sellers, err := subscriberTestSettings(t).providers()
	if err != nil {
		_ = initial.Close()
		t.Fatal(err)
	}
	if binding, err := startPublicSubscriberRuntime(ctx, primary, initial, sellers); err == nil || binding != nil {
		_ = initial.Close()
		t.Fatal("runtime accepted an unmigrated journal")
	}
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.MigratePremiumJournal(ctx, primary.Path, journalPath); err != nil {
		t.Fatal(err)
	}
	unlockPrimary, err := store.LockApplication(primary.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlockPrimary)
	journal, err := primary.OpenLifecycleJournal(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	unlockJournal, err := store.LockApplication(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlockJournal)
	if binding, err := startPublicSubscriberRuntime(ctx, nil, journal, sellers); err == nil || binding != nil {
		t.Fatal("runtime accepted a missing primary")
	}
	binding, err := startPublicSubscriberRuntime(ctx, primary, journal, sellers)
	if err != nil || binding == nil {
		t.Fatalf("migrated journal did not start subscriber recovery: %v", err)
	}
	if worker, err := binding.PrepareAppleReconciliation(ctx, nil); err != nil || worker != nil {
		t.Fatal("configured subscriber recovery implicitly created an Apple worker", err)
	}
	if worker, err := binding.PreparePlayReconciliation(ctx, nil); err != nil || worker != nil {
		t.Fatal("configured subscriber recovery implicitly created a Play worker", err)
	}
	settings := subscriberTestSettings(t)
	settings.Apple.Reconcile = true
	settings.Play.RTDN = &publicSubscriberRTDN{Project: "fixture-project", Subscription: "fixture-play-rtdn",
		TokenFile: filepath.Join(t.TempDir(), "pubsub-token.json")}
	sellers, err = settings.providers()
	if err != nil {
		t.Fatal(err)
	}
	binding, err = startPublicSubscriberRuntime(ctx, primary, journal, sellers)
	if err != nil {
		t.Fatal(err)
	}
	if worker, err := binding.PrepareAppleReconciliation(ctx, nil); err != nil || worker == nil {
		t.Fatal("explicitly enabled Apple settings could not prepare the worker", err)
	}
	if worker, err := binding.PreparePlayReconciliation(ctx, nil); err != nil || worker == nil {
		t.Fatal("the explicit Play subscription could not prepare the worker", err)
	}
	schema, err := sql.Open("sqlite3", journalPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = schema.Close() })
	if _, err := schema.ExecContext(ctx, "DROP TABLE billing_play_public_ack_windows"); err != nil {
		t.Fatal(err)
	}
	binding, err = startPublicSubscriberRuntime(ctx, primary, journal, sellers)
	if err != nil || binding == nil {
		t.Fatal("worker schema failure also disabled subscriber status", err)
	}
	if worker, err := binding.PreparePlayReconciliation(ctx, nil); err == nil || worker != nil {
		t.Fatal("Play worker started without its verified acknowledgment schema", err)
	}
	settings.Play.RTDN.TokenFile = settings.Play.TokenFile
	if _, err := settings.providers(); err == nil {
		t.Fatal("Play Publisher and Pub/Sub were allowed to share token input")
	}
}

func TestPublicSubscriberPlayTokenRefreshReadsTheCurrentScopedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "publisher-token.json")
	now := time.Unix(1797111754, 0)
	read := publicSubscriberPlayAccess(path, func() time.Time { return now })
	if _, err := read(t.Context()); err == nil {
		t.Fatal("missing token was accepted")
	}
	for _, value := range []string{strings.Repeat("a", 30), strings.Repeat("b", 30)} {
		next := path + ".next"
		if err := os.WriteFile(next, subscriberTestJSON(t, map[string]any{"access_token": value, "expires_unix": now.Add(time.Minute).Unix()}), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
		if observed, err := read(t.Context()); err != nil || observed != value {
			t.Fatalf("fresh token unavailable: %v", err)
		}
	}
	now = now.Add(time.Minute)
	if _, err := read(t.Context()); err == nil {
		t.Fatal("expired token was accepted")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := read(cancelled); err == nil {
		t.Fatal("cancelled token read was accepted")
	}
}

func TestPublicAppleCheckoutConfigPreservesRecovery(t *testing.T) {
	settings := subscriberTestSettings(t)
	entry := config.PublicReviewerIngress{Addr: "127.0.0.1:18383", AccessTeam: "example-team", AccessAudience: "public-edge", AccessServiceID: "edge-service"}
	scope := sha256.Sum256([]byte("disposable Apple release configuration"))
	valid := publicAppleCheckoutSettings{AppID: "TEAM000000.dev.mychef.app", AttestedVersion: "3.1",
		Revision: 7, Scope: hex.EncodeToString(scope[:])}
	load := func(t *testing.T, data []byte) (*httpapi.PublicAppleCheckoutBinding, error) {
		t.Helper()
		settings.Apple.Checkout = data
		path, pin := subscriberTestFile(t, subscriberTestJSON(t, settings))
		sellers, err := loadPublicSubscriberStores(path, pin, entry)
		if len(sellers) != 2 || sellers[billing.Apple].Provider == nil || sellers[billing.Play].Provider == nil {
			t.Fatal("optional Apple checkout settings disabled subscriber recovery")
		}
		return sellers[billing.Apple].AppleCheckout, err
	}
	if checkout, err := load(t, nil); err != nil || checkout != nil {
		t.Fatal("recovery-only settings implicitly enabled Apple checkout", err)
	}
	checkout, err := load(t, subscriberTestJSON(t, valid))
	if err != nil || checkout == nil || checkout.AppID != valid.AppID || checkout.AttestedVersion != valid.AttestedVersion ||
		checkout.Revision != valid.Revision || checkout.Scope != scope || checkout.Group != settings.Apple.Group {
		t.Fatal("exact optional Apple binding did not load", err)
	}
	for name, modify := range map[string]func(*publicAppleCheckoutSettings){
		"wrong bundle": func(b *publicAppleCheckoutSettings) { b.AppID = "TEAM000000.com.gkldevelopment.mychef.preview" },
		"build alias":  func(b *publicAppleCheckoutSettings) { b.AttestedVersion = "latest" },
		"zero revision": func(b *publicAppleCheckoutSettings) {
			b.Revision = 0
		},
		"scope zero": func(b *publicAppleCheckoutSettings) { b.Scope = strings.Repeat("0", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			fault := valid
			modify(&fault)
			if checkout, err := load(t, subscriberTestJSON(t, fault)); checkout != nil || !errors.Is(err, errPublicAppleCheckoutConfig) {
				t.Fatal("invalid Apple checkout binding was admitted")
			}
		})
	}
	for _, unsupported := range [][]byte{[]byte(`null`), []byte(`{"checkout_enabled":true}`),
		[]byte(`{"revision":7,"revision":8}`)} {
		if checkout, err := load(t, unsupported); checkout != nil || !errors.Is(err, errPublicAppleCheckoutConfig) {
			t.Fatal("unsupported Apple checkout input was admitted")
		}
	}
}

func TestPublicAppleOptionalIsolationDoesNotWeakenConfigEnvelope(t *testing.T) {
	settings := subscriberTestSettings(t)
	settings.Apple.Checkout = subscriberTestJSON(t, publicAppleCheckoutSettings{
		AppID: "TEAM000000.dev.mychef.app", AttestedVersion: "3.1", Revision: 7,
		Scope: strings.Repeat("a", 64),
	})
	original := subscriberTestJSON(t, settings)
	entry := config.PublicReviewerIngress{Addr: "127.0.0.1:18383", AccessTeam: "example-team", AccessAudience: "public-edge", AccessServiceID: "edge-service"}
	for _, test := range []struct {
		name, target, replacement string
	}{
		{"duplicate root", `"environment":"production"`, `"environment":"production","environment":"production"`},
		{"duplicate provider sibling", `"app_record":6838474400`, `"app_record":6838474400,"app_record":6838474400`},
		{"duplicate optional member", `"checkout":{`, `"checkout":null,"checkou\u0074":{`},
		{"unknown provider sibling", `"app_record":6838474400`, `"app_record":6838474400,"unapproved":true`},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := bytes.Replace(original, []byte(`"revision":7`), []byte(`"revision":7,"revision":8`), 1)
			substituted := bytes.Replace(raw, []byte(test.target), []byte(test.replacement), 1)
			if bytes.Equal(raw, original) || bytes.Equal(raw, substituted) {
				t.Fatal("duplicate-configuration fixture did not change")
			}
			path, pin := subscriberTestFile(t, substituted)
			sellers, err := loadPublicSubscriberStores(path, pin, entry)
			if sellers != nil || !errors.Is(err, errPublicSubscriberConfig) {
				t.Fatal("optional Apple isolation weakened the protected provider envelope")
			}
		})
	}
}
