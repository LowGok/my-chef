package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/notifications"
)

func TestPilotAPNsSourceRetirementFencesDispatch(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		before    bool
		replace   bool
		result    notifications.State
		wantState string
	}{
		{name: "remove before send", before: true, wantState: "suppressed"},
		{name: "replace before send", before: true, replace: true, wantState: "suppressed"},
		{name: "accepted during removal", result: notifications.Accepted, wantState: "accepted"},
		{name: "temporary during removal", result: notifications.Temporary, wantState: "suppressed"},
		{name: "invalidated after same-token enrollment", result: notifications.InvalidRegistration, wantState: "permanent"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			s, service, actors, _ := reminderDispatchFixture(t, 2)
			const pilotFamily = "00000000000000000000000000000002"
			const previewFamily = "00000000000000000000000000000001"
			token := strings.Repeat("a", 64)
			minimisationSQL(t, s, "DELETE FROM reminder_installations WHERE family_id=?", pilotFamily)
			if _, err := s.SetNativeIdentityPolicy(ctx, 0, true, 0, time.Now()); err != nil {
				t.Fatal(err)
			}
			minimisationSQL(t, s, "UPDATE native_families SET identity_lane='app',identity_revision=1,platform='ios' WHERE id=?", pilotFamily)
			if err := service.SetIdentityProviderRoute("app", "production", func(provider string) bool { return provider == "apns" }); err != nil {
				t.Fatal(err)
			}
			register := func(token string) {
				t.Helper()
				if err := service.Register(ctx, actors[1], pilotFamily, "ios", "apns", token, true); err != nil {
					t.Fatal(err)
				}
			}
			retire := func() {
				t.Helper()
				if scenario.replace {
					register(strings.Repeat("b", 64))
					return
				}
				if err := service.Unregister(ctx, actors[1], pilotFamily, "ios"); err != nil {
					t.Fatal(err)
				}
				// The same physical installation can later regain the same Apple token.
				register(token)
			}
			register(token)
			if err := service.evaluateReminderPreferences(ctx); err != nil {
				t.Fatal(err)
			}

			// The queue does not order deliveries by lane.
			var preview string
			var pilotDelivery notifications.Delivery
			var pilotDispatch reminderDispatch
			var pilotTag []byte
			for range 2 {
				delivery, dispatch, tag, err := service.claimReminder(ctx)
				if err != nil || dispatch.Reference == "" {
					t.Fatal("reminder not claimed", err)
				}
				switch dispatch.FamilyID {
				case pilotFamily:
					pilotDelivery, pilotDispatch, pilotTag = delivery, dispatch, tag
				case previewFamily:
					preview = dispatch.Reference
					if _, err := service.submitClaimedReminder(ctx, delivery, dispatch, tag, func(context.Context, notifications.Delivery) notifications.Result {
						return notifications.Result{State: notifications.Accepted}
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if pilotDispatch.Reference == "" || preview == "" {
				t.Fatal("expected a claim for both lanes")
			}

			if scenario.before {
				retire()
			}
			wire := false
			_, err := service.submitClaimedReminder(ctx, pilotDelivery, pilotDispatch, pilotTag, func(call context.Context, d notifications.Delivery) notifications.Result {
				release, allowed := notifications.BeginSubmission(call)
				release()
				if !allowed {
					return notifications.Result{State: notifications.Permanent}
				}
				wire = true
				if d.Provider != "apns" || d.Token != token {
					t.Fatal("provider received the wrong synthetic delivery")
				}
				if !scenario.before {
					retire()
				}
				return notifications.Result{State: scenario.result}
			})
			if err != nil || wire == scenario.before {
				t.Fatalf("provider admission %t with prior retirement %t: %v", wire, scenario.before, err)
			}
			var state string
			var revoked bool
			if err := s.SQL.QueryRow("SELECT state,consent_revoked FROM reminder_dispatches WHERE reference=?", pilotDispatch.Reference).Scan(&state, &revoked); err != nil || state != scenario.wantState || !revoked {
				t.Fatalf("retired dispatch state = %s, revoked = %t: %v", state, revoked, err)
			}
			if _, err := service.OpenReminder(ctx, actors[1], pilotDispatch.Reference); !errors.Is(err, ErrReminderMissing) {
				t.Fatal("retired Pilot reference opened", err)
			}
			if prefs, err := service.Preferences(ctx, actors[1], pilotFamily); err != nil || !prefs.DeviceEnabled {
				t.Fatal("late provider result changed the new registration", err)
			}
			if week, err := service.OpenReminder(ctx, actors[0], preview); err != nil || week == "" {
				t.Fatal("Pilot retirement affected the Preview control", err)
			}
		})
	}
}

func TestPublicNotificationMigrationFencesRetiredPilotAPNsDispatch(t *testing.T) {
	s, owner, occurrence, _ := publicNotificationPriorStore(t)
	cases := []struct {
		name      string
		id        string
		lane      string
		state     string
		enrolled  bool
		wantState string
		revoked   bool
	}{
		{name: "accepted then removed", id: "1", lane: "app", state: "accepted", wantState: "accepted", revoked: true},
		{name: "pending without installation", id: "2", lane: "app", state: "pending", wantState: "suppressed", revoked: true},
		{name: "healthy pilot", id: "3", lane: "app", state: "accepted", enrolled: true, wantState: "accepted"},
		{name: "Preview", id: "4", lane: "preview", state: "accepted", wantState: "accepted"},
	}
	for _, prior := range cases {
		family := "a" + strings.Repeat(prior.id, 31)
		anchor := "old-ios-" + prior.id
		ref := "b" + strings.Repeat(prior.id, 31)
		revision := 7
		if prior.lane == "preview" {
			revision = 0
		}
		minimisationSQL(t, s, "INSERT INTO sessions(hash,user_id,expires_unix) SELECT ?,user_id,9999999998 FROM sessions WHERE hash='retained-session'", anchor)
		minimisationSQL(t, s, `INSERT INTO native_families
(id,anchor_hash,platform,expires_unix,identity_lane,identity_revision)
VALUES(?,?,'ios',9999999998,?,?)`, family, anchor, prior.lane, revision)
		minimisationSQL(t, s, `INSERT INTO reminder_installations
(family_id,incarnation,platform,provider,token_tag,token_cipher,refreshed_unix,identity_lane,environment,identity_revision)
VALUES(?,?,'ios','apns',randomblob(32),randomblob(100),100,?,'production',?)`, family, owner, prior.lane, revision)
		minimisationSQL(t, s, `INSERT INTO reminder_dispatches
(reference,occurrence,family_id,state,next_attempt,identity_lane,environment,identity_revision)
VALUES(?,?,?,?,110,?,'production',?)`, ref, occurrence, family, prior.state, prior.lane, revision)
		if !prior.enrolled {
			minimisationSQL(t, s, "DELETE FROM reminder_installations WHERE family_id=?", family)
		}
	}
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range cases {
		ref := "b" + strings.Repeat(want.id, 31)
		var state string
		var revoked bool
		if err := s.SQL.QueryRow("SELECT state,consent_revoked FROM reminder_dispatches WHERE reference=?", ref).Scan(&state, &revoked); err != nil || state != want.wantState || revoked != want.revoked {
			t.Errorf("%s: state %s, revoked %t, error %v", want.name, state, revoked, err)
		}
	}
}
