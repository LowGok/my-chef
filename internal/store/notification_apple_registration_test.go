package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAppleFreshRegistrationRejectsRetainedTokenAndFencesConcurrentWrites(t *testing.T) {
	ctx := t.Context()
	s, service, actors, advance := reminderDispatchFixture(t, 3)
	const pilot = "00000000000000000000000000000001"
	const release = "00000000000000000000000000000002"
	const third = "00000000000000000000000000000003"
	at := service.now()
	if _, err := s.SetNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
		t.Fatal(err)
	}
	public := WithPublicNativeIdentityAuthority(ctx, 1, 0)
	minimisationSQL(t, s, "DELETE FROM reminder_installations WHERE family_id IN (?,?)", pilot, release)
	minimisationSQL(t, s, "UPDATE native_families SET identity_lane='app',identity_revision=1,platform='ios' WHERE id IN (?,?)", pilot, third)
	minimisationSQL(t, s, "UPDATE native_families SET identity_lane='public-app',identity_revision=1,platform='ios' WHERE id=?", release)
	for _, lane := range []string{"app", PublicNativeLane} {
		if err := service.SetIdentityProviderRoute(lane, "production", func(provider string) bool { return provider == "apns" }); err != nil {
			t.Fatal(err)
		}
	}
	prefs := ReminderPreferences{Zone: "Europe/Brussels", Current: true}
	if _, err := service.SetPreferences(public, actors[1], prefs); err != nil {
		t.Fatal(err)
	}
	retained, fresh := strings.Repeat("12", 32), strings.Repeat("ab", 32)
	if err := service.Register(ctx, actors[0], pilot, "ios", "apns", retained, true); err != nil {
		t.Fatal(err)
	}
	// Reproduce a live row made by the older writer, with only the legacy tag.
	minimisationSQL(t, s, "UPDATE reminder_installations SET apple_callback_tag=NULL WHERE family_id=?", pilot)
	approved := appleReminderAuthority{
		actor: actors[1], family: release, lane: PublicNativeLane,
		device: sha256.Sum256([]byte("disposable key")), build: sha256.Sum256([]byte("disposable release")),
		consent: appleReminderConsent{preference: 1},
	}
	freshDigest, err := appleCallbackDigest([]byte(fresh))
	if err != nil {
		t.Fatal(err)
	}
	retainedDigest, err := appleCallbackDigest([]byte(retained))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.reserveAppleReminderRegistration(public, approved, freshDigest); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("incomplete legacy index treated the fresh token as unknown", err)
	}
	if err := service.BackfillAppleReminderCallbacks(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.reserveAppleReminderRegistration(public, approved, retainedDigest); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("same-account Pilot token qualified as fresh on public", err)
	}
	permit, err := service.reserveAppleReminderRegistration(public, approved, freshDigest)
	if err != nil || len(permit.Permit) != 64 || permit.ServerTime != at.Unix() || permit.ExpiresAt != at.Add(time.Minute).Unix() {
		t.Fatal("genuinely fresh token did not acquire its reservation", err)
	}
	if err := service.Register(ctx, actors[0], pilot, "ios", "apns", fresh, true); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("previous lane claimed a token after the fresh reservation", err)
	}
	if err := service.Register(public, actors[1], release, "ios", "apns", strings.Repeat("44", 32), true); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("alternate registration raced the reserved family", err)
	}
	wrong := approved
	wrong.device[0] ^= 128
	if err := service.registerReservedAppleReminder(public, wrong, permit.Permit, fresh); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("different device used a fresh permit", err)
	}
	wrong = approved
	wrong.build[0] ^= 128
	if err := service.registerReservedAppleReminder(public, wrong, permit.Permit, fresh); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("different build used a fresh permit", err)
	}
	if err := service.registerReservedAppleReminder(public, approved, permit.Permit, retained); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("retained token substituted for the reserved fresh token", err)
	}
	start := make(chan struct{})
	done := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			done <- service.registerReservedAppleReminder(public, approved, permit.Permit, fresh)
		}()
	}
	close(start)
	succeeded := 0
	for range 2 {
		if err := <-done; err == nil {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatalf("concurrent registration committed %d times", succeeded)
	}
	var active int
	if err := s.SQL.QueryRow("SELECT count(*) FROM reminder_installations WHERE provider='apns' AND apple_callback_tag IS NOT NULL").Scan(&active); err != nil || active != 2 {
		t.Fatal("fresh registration disturbed prior APNs enrollment", active, err)
	}
	renewal, err := service.reserveAppleReminderRegistration(public, approved, freshDigest)
	if err != nil {
		t.Fatal("already registered same-account public token could not renew", err)
	}
	advance(at.Add(2 * time.Minute))
	if err := service.registerReservedAppleReminder(public, approved, renewal.Permit, fresh); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("expired permit authorized renewal", err)
	}
	deviceOptOut, err := service.reserveAppleReminderRegistration(public, approved, freshDigest)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Unregister(public, approved.actor, approved.family, "ios"); err != nil {
		t.Fatal(err)
	}
	if err := service.registerReservedAppleReminder(public, approved, deviceOptOut.Permit, fresh); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("device opt-out left a usable permit", err)
	}
	approved.consent.device++
	categoryOptOut, err := service.reserveAppleReminderRegistration(public, approved, freshDigest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetPreferences(public, approved.actor, ReminderPreferences{Zone: prefs.Zone}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetPreferences(public, approved.actor, prefs); err != nil {
		t.Fatal(err)
	}
	approved.consent.preference += 2
	if err := service.registerReservedAppleReminder(public, approved, categoryOptOut.Permit, fresh); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("reopt-in revived an old permit", err)
	}
	if err := service.BackfillAppleReminderCallbacks(ctx); err != nil {
		t.Fatal("idempotent backfill could not recheck exact index", err)
	}

	minimisationSQL(t, s, "UPDATE reminder_installations SET token_tag=randomblob(32) WHERE family_id=?", pilot)
	if _, err := service.reserveAppleReminderRegistration(public, approved, freshDigest); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("stale index from an earlier writer did not close the fresh gate", err)
	}
	if err := service.BackfillAppleReminderCallbacks(ctx); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("corrupt legacy token identity was reindexed", err)
	}
}

func TestAppleFreshReservationCannotOutliveWithdrawal(t *testing.T) {
	for _, action := range []string{"device opt out", "preference opt out and in"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			s, service, actors, _ := reminderDispatchFixture(t, 2)
			const release = "00000000000000000000000000000002"
			at := service.now()
			if _, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
				t.Fatal(err)
			}
			public := WithPublicNativeIdentityAuthority(ctx, 1, 0)
			minimisationSQL(t, s, "DELETE FROM reminder_installations WHERE family_id=?", release)
			minimisationSQL(t, s, "UPDATE native_families SET identity_lane='public-app',identity_revision=1,platform='ios' WHERE id=?", release)
			actor := actors[1]
			actor.SessionHash = strings.Repeat("d", 64)
			minimisationSQL(t, s, "INSERT INTO sessions(hash,user_id,expires_unix) SELECT ?,user_id,expires_unix FROM sessions WHERE hash=?", actor.SessionHash, actors[1].SessionHash)
			minimisationSQL(t, s, "INSERT INTO native_accesses(hash,family_id) VALUES(?,?)", actor.SessionHash, release)
			if err := service.SetIdentityProviderRoute(PublicNativeLane, "production", func(provider string) bool { return provider == "apns" }); err != nil {
				t.Fatal(err)
			}
			prefs := ReminderPreferences{Zone: "Europe/Brussels", Current: true}
			if _, err := service.SetPreferences(public, actor, prefs); err != nil {
				t.Fatal(err)
			}
			token := strings.Repeat("7e", 32)
			callback, err := appleCallbackDigest([]byte(token))
			if err != nil {
				t.Fatal(err)
			}
			fields := AppleReminderActionInput{CallbackDigest: hex.EncodeToString(callback[:])}
			challenge, err := service.IssueAppleReminderBootstrap(public, actor, release, PublicNativeLane, AppleReminderBootstrapInput{Operation: "reserve", AppleReminderActionInput: fields})
			if err != nil {
				t.Fatal(err)
			}
			attested := AppleReminderDevice{Device: sha256.Sum256([]byte("fixture-device")), Build: sha256.Sum256([]byte("fixture-build")), NotificationsAllowed: true}
			verifier := func(context.Context, AppleReminderVerification) (AppleReminderDevice, error) {
				// The challenge was consumed by Exchange before verification. Place a
				// deterministic committed device/category transition in that gap.
				if action == "device opt out" {
					if err := service.Unregister(public, actor, release, "ios"); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := service.SetPreferences(public, actor, ReminderPreferences{Zone: prefs.Zone}); err != nil {
						t.Fatal(err)
					}
					if _, err := service.SetPreferences(public, actor, prefs); err != nil {
						t.Fatal(err)
					}
				}
				return attested, nil
			}
			result, err := service.ExchangeAppleReminder(public, verifier, actor, release, PublicNativeLane, "reserve", AppleReminderExchangeInput{Bootstrap: challenge.Bootstrap, Attestation: "dGVzdA==", AppleReminderActionInput: fields})
			if !errors.Is(err, ErrReminderPermission) || result.Registration != nil {
				t.Fatal("pre-withdrawal assertion issued a new permit", err)
			}
		})
	}
}
