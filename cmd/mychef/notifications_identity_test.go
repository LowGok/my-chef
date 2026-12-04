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
	preview, app := new(notifications.PushSender), new(notifications.PushSender)
	for _, lane := range []string{"", "preview"} {
		if selectPushSender(lane, preview, app) != preview {
			t.Fatal("legacy sender changed")
		}
	}
	if selectPushSender("app", preview, app) != app {
		t.Fatal("candidate did not select its sender")
	}
	if selectPushSender("app", preview, nil) != nil || selectPushSender("unknown", preview, app) != nil {
		t.Fatal("missing route fell back to Preview")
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
	settings, send, err := configurePush(s, reader, false)
	if err != nil || settings == nil || send == nil {
		t.Fatalf("app-only sender did not start: %v", err)
	}
	checkAppOnlyPushRegistration(t, s, settings)
	for _, lane := range []string{"", "preview", "unknown"} {
		if got := send(t.Context(), notifications.Delivery{IdentityLane: lane}); got.State != notifications.Permanent {
			t.Fatalf("unconfigured lane %q could send: %v", lane, got.State)
		}
	}
	if _, _, err := configurePush(s, reader, true); err == nil {
		t.Fatal("fixture accepted a live sender configuration")
	}
	config.App = nil
	writeConfig(config)
	if _, _, err := configurePush(s, reader, false); err == nil {
		t.Fatal("configuration with no sender was accepted")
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
