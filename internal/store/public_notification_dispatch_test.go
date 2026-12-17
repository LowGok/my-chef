package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/notifications"
)

func publicReminderFixture(t *testing.T) (*Store, *ReminderSettings, []PersonalActor) {
	t.Helper()
	ctx := t.Context()
	s, service, actors, _ := reminderDispatchFixture(t, 2)
	policy, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	family := "00000000000000000000000000000002"
	minimisationSQL(t, s, "DELETE FROM reminder_installations WHERE family_id=?", family)
	minimisationSQL(t, s, "UPDATE native_families SET identity_lane='public-app',identity_revision=? WHERE id=?", policy.Revision, family)
	if err := service.SetIdentityProviderRoute(PublicNativeLane, "development", func(string) bool { return true }); err == nil {
		t.Fatal("public reminders accepted a development route")
	}
	if err := service.SetIdentityProviderRoute(PublicNativeLane, "production", func(provider string) bool { return provider == "fcm" }); err != nil {
		t.Fatal(err)
	}
	authority := WithPublicNativeIdentityAuthority(ctx, policy.Revision, 0)
	publicPrefs := ReminderPreferences{Zone: "Europe/Brussels", Current: true}
	if _, err := service.SetPreferences(authority, actors[1], publicPrefs); err != nil {
		t.Fatal(err)
	}
	if err := service.Register(authority, actors[1],
		family, "android", "fcm", strings.Repeat("3", 64), true); err != nil {
		t.Fatal(err)
	}
	// The production queue makes no ordering promise for equally due lanes.
	// Keep the fixture's Preview control ahead of the public copy under test.
	if err := service.evaluateReminderPreferences(ctx); err != nil {
		t.Fatal(err)
	}
	minimisationSQL(t, s, "UPDATE reminder_occurrences SET next_check=1 WHERE public_app=1")
	return s, service, actors
}

func consumePreviewReminder(t *testing.T, service *ReminderSettings) string {
	t.Helper()
	var reference string
	sent, err := service.RunReminderStep(t.Context(), func(_ context.Context, d notifications.Delivery) notifications.Result {
		if d.IdentityLane != "preview" || d.Token != strings.Repeat("1", 64) {
			t.Fatal("Preview lost its original registration")
		}
		reference = d.Reference
		return notifications.Result{State: notifications.Accepted}
	})
	if err != nil || !sent || reference == "" {
		t.Fatal("Preview dispatch did not complete", err)
	}
	return reference
}

func TestPublicReminderUsesPublicPolicyForSubmissionAndTap(t *testing.T) {
	s, service, actors := publicReminderFixture(t)
	ctx := t.Context()
	preview := consumePreviewReminder(t, service)
	browser := PersonalActor{UserID: actors[1].UserID, SessionHash: "same-owner-browser-session"}
	minimisationSQL(t, s, "INSERT INTO sessions(hash,user_id,expires_unix) SELECT ?,user_id,expires_unix FROM sessions WHERE hash=?",
		browser.SessionHash, actors[1].SessionHash)
	var public string
	sent, err := service.RunReminderStep(ctx, func(call context.Context, d notifications.Delivery) notifications.Result {
		release, allowed := notifications.BeginSubmission(call)
		defer release()
		if !allowed || d.IdentityLane != PublicNativeLane || d.Environment != "production" || d.Token != strings.Repeat("3", 64) {
			t.Fatal("public provider submission did not require its own lane and policy")
		}
		public = d.Reference
		return notifications.Result{State: notifications.Accepted}
	})
	if err != nil || !sent || public == "" {
		t.Fatal("public dispatch could not complete while Pilot was closed", err)
	}
	if got, err := service.OpenReminder(WithPublicNativeIdentityAuthority(ctx, 1, 0), actors[1], public); got == "" || err != nil {
		t.Fatal("public tap rejected its current authority", err)
	}
	if _, err := service.OpenReminder(ctx, actors[0], public); !errors.Is(err, ErrReminderMissing) {
		t.Fatal("Preview opened a public notification", err)
	}
	if _, err := s.SetPublicNativeIdentityPolicy(ctx, 1, false, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := service.OpenReminder(WithPublicNativeIdentityAuthority(ctx, 1, 0), actors[1], public); err == nil {
		t.Fatal("withdrawn public notification opened")
	}
	if _, err := service.OpenReminder(ctx, browser, public); !errors.Is(err, ErrReminderMissing) {
		t.Fatal("same-owner browser opened a withdrawn public reminder", err)
	}
	if got, err := service.OpenReminder(ctx, browser, preview); got == "" || err != nil {
		t.Fatal("legacy browser reminder no longer opened", err)
	}
	if got, err := service.OpenReminder(ctx, actors[0], preview); got == "" || err != nil {
		t.Fatal("withdrawing public notifications affected Preview", err)
	}
}

func TestPublicReminderWithdrawalFencesClaimBeforeWire(t *testing.T) {
	s, service, _ := publicReminderFixture(t)
	ctx := t.Context()
	consumePreviewReminder(t, service)
	delivery, dispatch, tag, err := service.claimReminder(ctx)
	if err != nil || dispatch.Reference == "" || delivery.IdentityLane != PublicNativeLane {
		t.Fatal("public notification not claimed", err)
	}
	if _, err := s.SetPublicNativeIdentityPolicy(ctx, 1, false, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	var wire int
	_, err = service.submitClaimedReminder(ctx, delivery, dispatch, tag, func(call context.Context, _ notifications.Delivery) notifications.Result {
		release, allowed := notifications.BeginSubmission(call)
		defer release()
		if allowed {
			wire++
		}
		return notifications.Result{State: notifications.Permanent}
	})
	if err != nil || wire != 0 {
		t.Fatal("claimed public reminder crossed the cutoff", err)
	}
	var state string
	if err := s.SQL.QueryRow("SELECT state FROM reminder_dispatches WHERE reference=?", dispatch.Reference).Scan(&state); err != nil || state != "suppressed" {
		t.Fatal("withdrawn public claim was not retired", state, err)
	}
}

func TestPublicReminderChangedConsentFencesClaimBeforeWire(t *testing.T) {
	for _, change := range []string{"unregister", "replace token", "disable preference", "disable and re-enable", "re-register same token"} {
		t.Run(change, func(t *testing.T) {
			s, service, actors := publicReminderFixture(t)
			ctx := WithPublicNativeIdentityAuthority(t.Context(), 1, 0)
			consumePreviewReminder(t, service)
			delivery, dispatch, tag, err := service.claimReminder(ctx)
			if err != nil || dispatch.Reference == "" || delivery.IdentityLane != PublicNativeLane {
				t.Fatal("public notification not claimed", err)
			}
			switch change {
			case "unregister":
				err = service.Unregister(ctx, actors[1], dispatch.FamilyID, "android")
			case "replace token":
				err = service.Register(ctx, actors[1], dispatch.FamilyID, "android", "fcm", strings.Repeat("4", 64), true)
			case "disable preference":
				_, err = service.SetPreferences(ctx, actors[1], ReminderPreferences{Zone: "Europe/Brussels"})
			case "re-register same token":
				if err := service.Unregister(ctx, actors[1], dispatch.FamilyID, "android"); err != nil {
					t.Fatal(err)
				}
				err = service.Register(ctx, actors[1], dispatch.FamilyID, "android", "fcm", strings.Repeat("3", 64), true)
			case "disable and re-enable":
				if _, err := service.SetPreferences(ctx, actors[1], ReminderPreferences{Zone: "Europe/Brussels"}); err != nil {
					t.Fatal(err)
				}
				if _, err := service.SetPreferences(ctx, actors[1], ReminderPreferences{Zone: "Europe/Brussels", Current: true}); err != nil {
					t.Fatal(err)
				}
				err = service.Register(ctx, actors[1], dispatch.FamilyID, "android", "fcm", strings.Repeat("3", 64), true)
			}
			if err != nil {
				t.Fatal(err)
			}
			var wire int
			_, err = service.submitClaimedReminder(ctx, delivery, dispatch, tag, func(call context.Context, _ notifications.Delivery) notifications.Result {
				release, allowed := notifications.BeginSubmission(call)
				defer release()
				if allowed {
					wire++
				}
				return notifications.Result{State: notifications.Permanent}
			})
			if err != nil || wire != 0 {
				t.Fatalf("changed consent crossed the wire gate, attempts %d: %v", wire, err)
			}
			var state string
			if err := s.SQL.QueryRow("SELECT state FROM reminder_dispatches WHERE reference=?", dispatch.Reference).Scan(&state); err != nil || state != "suppressed" {
				t.Fatal("ineligible public claim was not retired", state, err)
			}
		})
	}
}

func TestPublicReminderAdmittedOutcomeSurvivesConsentRevocation(t *testing.T) {
	for _, outcome := range []struct {
		name   string
		result notifications.State
		state  string
	}{
		{"accepted", notifications.Accepted, "accepted"},
		{"temporary", notifications.Temporary, "suppressed"},
		{"invalid registration", notifications.InvalidRegistration, "permanent"},
	} {
		t.Run(outcome.name, func(t *testing.T) {
			s, service, actors := publicReminderFixture(t)
			ctx := WithPublicNativeIdentityAuthority(t.Context(), 1, 0)
			consumePreviewReminder(t, service)
			delivery, dispatch, tag, err := service.claimReminder(ctx)
			if err != nil || dispatch.Reference == "" || delivery.IdentityLane != PublicNativeLane {
				t.Fatal("public notification not claimed", err)
			}
			_, err = service.submitClaimedReminder(ctx, delivery, dispatch, tag, func(call context.Context, _ notifications.Delivery) notifications.Result {
				release, allowed := notifications.BeginSubmission(call)
				defer release()
				if !allowed {
					t.Fatal("valid public registration failed admission")
				}
				if err := service.Unregister(ctx, actors[1], dispatch.FamilyID, "android"); err != nil {
					t.Fatal(err)
				}
				if err := service.Register(ctx, actors[1], dispatch.FamilyID, "android", "fcm", strings.Repeat("3", 64), true); err != nil {
					t.Fatal(err)
				}
				return notifications.Result{State: outcome.result}
			})
			if err != nil {
				t.Fatal(err)
			}
			var state string
			var revoked bool
			if err := s.SQL.QueryRow("SELECT state,consent_revoked FROM reminder_dispatches WHERE reference=?", dispatch.Reference).Scan(&state, &revoked); err != nil || !revoked || state != outcome.state {
				t.Fatalf("admitted result became state %s, revoked %t: %v", state, revoked, err)
			}
			prefs, err := service.Preferences(ctx, actors[1], dispatch.FamilyID)
			if err != nil || !prefs.DeviceEnabled {
				t.Fatal("old result altered the replacement registration", err)
			}
			if _, err := service.OpenReminder(ctx, actors[1], dispatch.Reference); !errors.Is(err, ErrReminderMissing) {
				t.Fatal("revoked reference remained openable", err)
			}
		})
	}
}

func TestPublicReminderOptOutRevokesPreviouslyAcceptedTap(t *testing.T) {
	s, service, actors := publicReminderFixture(t)
	ctx := WithPublicNativeIdentityAuthority(t.Context(), 1, 0)
	consumePreviewReminder(t, service)
	delivery, dispatch, tag, err := service.claimReminder(ctx)
	if err != nil || dispatch.Reference == "" || delivery.IdentityLane != PublicNativeLane {
		t.Fatal("public notification not claimed", err)
	}
	_, err = service.submitClaimedReminder(ctx, delivery, dispatch, tag, func(call context.Context, _ notifications.Delivery) notifications.Result {
		release, allowed := notifications.BeginSubmission(call)
		defer release()
		if !allowed {
			t.Fatal("valid public registration failed admission")
		}
		return notifications.Result{State: notifications.Accepted}
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.OpenReminder(ctx, actors[1], dispatch.Reference); err != nil {
		t.Fatal("agreed public reminder could not open before opt-out", err)
	}
	if err := service.Unregister(ctx, actors[1], dispatch.FamilyID, "android"); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.SQL.QueryRow("SELECT state FROM reminder_dispatches WHERE reference=?", dispatch.Reference).Scan(&state); err != nil || state != "accepted" {
		t.Fatal("device opt-out discarded the provider outcome", state, err)
	}
	if _, err := service.OpenReminder(ctx, actors[1], dispatch.Reference); !errors.Is(err, ErrReminderMissing) {
		t.Fatal("the previously accepted tap remained valid after device opt-out", err)
	}
}
