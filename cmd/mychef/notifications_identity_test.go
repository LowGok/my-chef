package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/notifications"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPushRouteSelectionNeverFallsBackToSibling(t *testing.T) {
	preview, app, public := new(notifications.PushSender), new(notifications.PushSender), new(notifications.PushSender)
	for _, lane := range []string{"", "preview"} {
		if selectPushSender(lane, preview, app, public) != preview {
			t.Fatal("legacy sender changed")
		}
	}
	if selectPushSender("app", preview, app, public) != app {
		t.Fatal("candidate did not select its sender")
	}
	if selectPushSender(store.PublicNativeLane, preview, app, public) != public {
		t.Fatal("public lane did not select its own sender")
	}
	if selectPushSender("app", preview, nil, public) != nil ||
		selectPushSender(store.PublicNativeLane, preview, app, nil) != nil ||
		selectPushSender("unknown", preview, app, public) != nil {
		t.Fatal("missing route fell back to Preview")
	}
}

func TestConfigurePublicPushRequiresAnExactProductionSender(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "test.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	apple := &notifications.ApplePush{
		Team: "TESTTEAM01", KeyID: "TESTKEY001", Topic: "dev.mychef.app",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), Environment: "production",
	}
	path := filepath.Join(dir, "push.json")
	t.Setenv("MYCHEF_PUSH_CONFIG_FILE", path)
	write := func() {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"StorageKey": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)),
			"Public":     pushIdentityConfig{Apple: apple},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reader := store.EntitlementReader(store.FixtureEntitlementLease{}, nil)
	write()
	settings, send, _, err := configurePush(s, reader, false)
	if err != nil || settings == nil || send == nil {
		t.Fatalf("public-only production sender did not initialize: %v", err)
	}
	for _, lane := range []string{"preview", "app", "unknown", store.PublicNativeLane} {
		if got := send(t.Context(), notifications.Delivery{IdentityLane: lane}); got.State != notifications.Permanent {
			t.Fatalf("attempt without an admitted scope could send on %s: %v", lane, got.State)
		}
	}
	apple.Environment = "development"
	write()
	if _, _, _, err := configurePush(s, reader, false); err == nil {
		t.Fatal("public sender accepted a development endpoint")
	}
}

func TestConfigurePushAcceptsAnIsolatedAppSender(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "test.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := pushConfig{
		StorageKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)),
		App: &pushIdentityConfig{Apple: &notifications.ApplePush{
			Team: "TESTTEAM01", KeyID: "TESTKEY001", Topic: "dev.mychef.app",
			PrivateKey:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
			Environment: "production",
		}},
	}
	path := filepath.Join(dir, "push.json")
	t.Setenv("MYCHEF_PUSH_CONFIG_FILE", path)
	writeConfig := func(config pushConfig) {
		t.Helper()
		body, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reader := store.EntitlementReader(store.FixtureEntitlementLease{}, nil)
	writeConfig(config)
	settings, send, _, err := configurePush(s, reader, false)
	if err != nil || settings == nil || send == nil {
		t.Fatalf("app-only sender did not start: %v", err)
	}
	checkAppOnlyPushRegistration(t, s, settings)
	for _, lane := range []string{"", "preview", "unknown"} {
		if got := send(t.Context(), notifications.Delivery{IdentityLane: lane}); got.State != notifications.Permanent {
			t.Fatalf("unconfigured lane %q could send: %v", lane, got.State)
		}
	}
	if _, _, _, err := configurePush(s, reader, true); err == nil {
		t.Fatal("fixture accepted a live sender configuration")
	}
	config.App = nil
	writeConfig(config)
	if _, _, _, err := configurePush(s, reader, false); err == nil {
		t.Fatal("configuration with no sender was accepted")
	}
}

func TestConfigureAppleHandoffRequiresBothProductionSenders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pilot := notifications.ApplePush{
		Team: "TESTTEAM01", KeyID: "TESTKEY001", Topic: "dev.mychef.app",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), Environment: "production",
	}
	public := pilot
	cfg := pushConfig{
		StorageKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)),
		App:        &pushIdentityConfig{Apple: &pilot},
		Public:     &pushIdentityConfig{Apple: &public},
	}
	t.Setenv("MYCHEF_PUSH_CONFIG_FILE", path)
	reader := store.EntitlementReader(store.FixtureEntitlementLease{}, nil)
	load := func(config pushConfig) (store.AppleReminderVerifier, error) {
		t.Helper()
		body, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		_, _, verify, err := configurePush(s, reader, false)
		return verify, err
	}
	if verify, err := load(cfg); err != nil || verify != nil {
		t.Fatal("existing push configuration opened the attestation route", err)
	}
	signed := []appleHandoffBuildConfig{
		{Lane: "app", Category: 2, BundleVersion: "41", ArtifactSHA256: strings.Repeat("12", 32)},
		{Lane: store.PublicNativeLane, Category: 2, BundleVersion: "42", ArtifactSHA256: strings.Repeat("34", 32)},
	}
	cfg.AppleHandoff = &appleHandoffConfig{Builds: signed}
	if verify, err := load(cfg); err != nil || verify == nil {
		t.Fatal("exact two-lane Apple configuration did not initialize", err)
	}
	for name, modify := range map[string]func(*pushConfig){
		"no paired sender": func(c *pushConfig) { c.App = nil },
		"extra approved build": func(c *pushConfig) {
			c.AppleHandoff.Builds = append(c.AppleHandoff.Builds, appleHandoffBuildConfig{
				Lane: "app", Category: 2, BundleVersion: "40", ArtifactSHA256: strings.Repeat("56", 32),
			})
		},
		"unpaired results":        func(c *pushConfig) { c.AppleHandoff.Builds = c.AppleHandoff.Builds[:1] },
		"development pilot":       func(c *pushConfig) { c.App.Apple.Environment = "development" },
		"other provider team":     func(c *pushConfig) { c.App.Apple.Team = "TESTTEAM02" },
		"malformed artifact":      func(c *pushConfig) { c.AppleHandoff.Builds[1].ArtifactSHA256 = strings.Repeat("AB", 32) },
		"duplicate signed fields": func(c *pushConfig) { c.AppleHandoff.Builds[1].BundleVersion = c.AppleHandoff.Builds[0].BundleVersion },
	} {
		t.Run(name, func(t *testing.T) {
			config := cfg
			app := pilot
			config.App = &pushIdentityConfig{Apple: &app}
			config.AppleHandoff = &appleHandoffConfig{Builds: append([]appleHandoffBuildConfig(nil), signed...)}
			modify(&config)
			if verify, err := load(config); err == nil || verify != nil {
				t.Fatal("invalid configuration armed the attestation route", err)
			}
		})
	}
}

func checkAppOnlyPushRegistration(t *testing.T, s *store.Store, settings *store.ReminderSettings) {
	t.Helper()
	ctx := t.Context()
	user, err := auth.New(s).Register(ctx, auth.Registration{
		Email: "push@example.test", Username: "pushfixture", FirstName: "Push", LastName: "Fixture",
		Password: "Disposable push fixture account!",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.DB.Model(&store.User{}).Where("user_id=?", user.ID).Update("email_verified_at", now.Unix()).Error; err != nil {
		t.Fatal(err)
	}
	policy, err := s.SetNativeIdentityPolicy(ctx, 0, true, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, lane := range []struct {
		name     string
		family   string
		revision int64
	}{
		{"preview", strings.Repeat("a", 32), 0},
		{"app", strings.Repeat("b", 32), policy.Revision},
	} {
		anchor, session := lane.name+"-anchor", lane.name+"-session"
		expiry := now.Add(time.Hour).Unix()
		if err := s.DB.Exec("INSERT INTO sessions(hash,user_id,expires_unix) VALUES(?,?,?),(?,?,?)",
			anchor, user.ID, expiry, session, user.ID, expiry).Error; err != nil {
			t.Fatal(err)
		}
		if err := s.DB.Exec("INSERT INTO native_families(id,anchor_hash,platform,expires_unix,identity_lane,identity_revision) VALUES(?,?,?,?,?,?)",
			lane.family, anchor, "ios", expiry, lane.name, lane.revision).Error; err != nil {
			t.Fatal(err)
		}
		if err := s.DB.Exec("INSERT INTO native_accesses(hash,family_id) VALUES(?,?)", session, lane.family).Error; err != nil {
			t.Fatal(err)
		}
		actor := store.PersonalActor{UserID: user.ID, SessionHash: session, Native: true}
		if _, err := settings.SetPreferences(ctx, actor, store.ReminderPreferences{Current: true, Zone: "Europe/Brussels"}); err != nil {
			t.Fatal(err)
		}
		token := strings.Repeat(lane.family[:1], 64)
		err := settings.Register(ctx, actor, lane.family, "ios", "apns", token, true)
		if lane.name == "preview" && !errors.Is(err, store.ErrReminderPermission) {
			t.Fatalf("an opted-in Preview device could register: %v", err)
		}
		if lane.name == "app" && err != nil {
			t.Fatalf("an opted-in app device could not register: %v", err)
		}
	}
	var count int
	if err := s.SQL.QueryRow("SELECT COUNT(*) FROM reminder_installations").Scan(&count); err != nil || count != 1 {
		t.Fatalf("unexpected registration count: %d, %v", count, err)
	}
}
