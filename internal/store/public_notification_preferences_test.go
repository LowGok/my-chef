package store

import (
	"testing"
)

func TestPublicReminderPreferencesDoNotRevokePrivateConsent(t *testing.T) {
	s, service, actors := publicReminderFixture(t)
	private := actors[0]
	public := actors[1]
	ctx := t.Context()
	publicAuthority := WithPublicNativeIdentityAuthority(ctx, 1, 0)
	publicFamily := "00000000000000000000000000000002"
	privateFamily := "00000000000000000000000000000001"

	if _, err := service.SetPreferences(publicAuthority, public, ReminderPreferences{Zone: "Europe/Brussels", Current: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetPreferences(publicAuthority, public, ReminderPreferences{Zone: "Europe/Brussels"}); err != nil {
		t.Fatal(err)
	}
	prefs, err := service.Preferences(ctx, private, privateFamily)
	if err != nil || !prefs.Current || !prefs.DeviceEnabled {
		t.Fatalf("public change revoked Preview schedule or registration: current %t device %t error %v", prefs.Current, prefs.DeviceEnabled, err)
	}
	prefs, err = service.Preferences(publicAuthority, public, publicFamily)
	if err != nil || prefs.Current || prefs.DeviceEnabled {
		t.Fatalf("public preference or registration survived its own opt-out: current %t device %t error %v", prefs.Current, prefs.DeviceEnabled, err)
	}
	consumePreviewReminder(t, service)
	var installed int
	if err := s.SQL.QueryRow("SELECT count(*) FROM reminder_installations WHERE identity_lane='public-app'").Scan(&installed); err != nil || installed != 0 {
		t.Fatal("public registration was retained after opt-out", err)
	}
}

func TestPrivateReminderPreferencesDoNotRevokePublicConsent(t *testing.T) {
	_, service, actors := publicReminderFixture(t)
	ctx := t.Context()
	publicAuthority := WithPublicNativeIdentityAuthority(ctx, 1, 0)
	publicFamily := "00000000000000000000000000000002"
	if _, err := service.SetPreferences(ctx, actors[0], ReminderPreferences{Zone: "Europe/Brussels"}); err != nil {
		t.Fatal(err)
	}
	prefs, err := service.Preferences(publicAuthority, actors[1], publicFamily)
	if err != nil || !prefs.Current || !prefs.DeviceEnabled {
		t.Fatalf("private opt-out affected public consent: current %t device %t error %v", prefs.Current, prefs.DeviceEnabled, err)
	}
}
