package store

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/notifications"
)

func TestAppleReminderHandoffMovesOnlyVerifiedEnrollment(t *testing.T) {
	for _, scenario := range []string{"commit", "wrong proof", "different account", "stale enrollment", "expired grant", "public withdrawal", "no consent", "occupied destination", "failed destination write"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			s, service, actors, _ := reminderDispatchFixture(t, 2)
			const pilot = "00000000000000000000000000000001"
			const release = "00000000000000000000000000000002"
			const token = "b9"
			value := strings.Repeat(token, 32)
			at := service.now()
			if _, err := s.SetNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
				t.Fatal(err)
			}
			public := WithPublicNativeIdentityAuthority(ctx, 1, 0)
			minimisationSQL(t, s, "DELETE FROM reminder_installations WHERE family_id IN (?,?)", pilot, release)
			minimisationSQL(t, s, "UPDATE native_families SET identity_lane='app',identity_revision=1,platform='ios' WHERE id=?", pilot)
			minimisationSQL(t, s, "UPDATE native_families SET identity_lane='public-app',identity_revision=1,platform='ios' WHERE id=?", release)
			for _, lane := range []string{"app", PublicNativeLane} {
				if err := service.SetIdentityProviderRoute(lane, "production", func(provider string) bool { return provider == "apns" }); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := service.SetPreferences(public, actors[1], ReminderPreferences{Zone: "Europe/Brussels", Current: true}); err != nil {
				t.Fatal(err)
			}
			register := func() {
				t.Helper()
				if err := service.Register(ctx, actors[0], pilot, "ios", "apns", value, true); err != nil {
					t.Fatal(err)
				}
			}
			register()
			var owner string
			var cipher []byte
			if err := s.SQL.QueryRow("SELECT incarnation,token_cipher FROM reminder_installations WHERE family_id=?", pilot).Scan(&owner, &cipher); err != nil {
				t.Fatal(err)
			}
			grant := appleReminderHandoff{
				sourceFamily: pilot, sourceSeal: sha256.Sum256(cipher), sourceRevision: 1,
				destinationFamily: release, destinationLane: PublicNativeLane, destinationRevision: 1,
				incarnation: owner, challenge: [32]byte{1, 2, 3}, deadline: at.Add(time.Minute),
			}
			raw, err := hex.DecodeString(value)
			if err != nil {
				t.Fatal(err)
			}
			prove := func(grant appleReminderHandoff) []byte {
				mac := hmac.New(sha256.New, raw)
				mac.Write([]byte("mychef-apns-handoff-v1\x00" + grant.destinationFamily + "\x00"))
				mac.Write(grant.challenge[:])
				return mac.Sum(nil)
			}
			proof := prove(grant)
			var delivery notifications.Delivery
			var dispatch reminderDispatch
			var claimedTag []byte
			if scenario == "commit" {
				if err := service.evaluateReminderPreferences(ctx); err != nil {
					t.Fatal(err)
				}
				delivery, dispatch, claimedTag, err = service.claimReminder(ctx)
				if err != nil || dispatch.Reference == "" || dispatch.FamilyID != pilot {
					t.Fatal("source reminder not claimed", err)
				}
			}
			wantExisting := 0
			switch scenario {
			case "wrong proof":
				proof[0] ^= 128
			case "different account":
				actors[1].UserID = 2
				minimisationSQL(t, s, "UPDATE sessions SET user_id=2 WHERE hash IN (?,?)", "dispatch-anchor-1", actors[1].SessionHash)
			case "stale enrollment":
				if err := service.Unregister(ctx, actors[0], pilot, "ios"); err != nil {
					t.Fatal(err)
				}
				register()
			case "expired grant":
				grant.deadline = at
			case "public withdrawal":
				if _, err := s.SetPublicNativeIdentityPolicy(ctx, 1, false, 0, at); err != nil {
					t.Fatal(err)
				}
			case "no consent":
				if _, err := service.SetPreferences(public, actors[1], ReminderPreferences{Zone: "Europe/Brussels"}); err != nil {
					t.Fatal(err)
				}
			case "occupied destination":
				wantExisting = 1
				if err := service.Register(public, actors[1], release, "ios", "apns", strings.Repeat("c7", 32), true); err != nil {
					t.Fatal(err)
				}
			case "failed destination write":
				minimisationSQL(t, s, `CREATE TRIGGER reject_handoff_fixture BEFORE INSERT ON reminder_installations
WHEN NEW.identity_lane='public-app' BEGIN SELECT RAISE(ABORT,'injected handoff failure'); END`)
			}
			moveErr := service.moveAppleReminderEnrollment(public, actors[1], grant, proof)
			var oldCount, newCount int
			read := func() {
				t.Helper()
				if err := s.SQL.QueryRow("SELECT count(*) FILTER(WHERE family_id=?),count(*) FILTER(WHERE family_id=?) FROM reminder_installations", pilot, release).Scan(&oldCount, &newCount); err != nil {
					t.Fatal(err)
				}
			}
			read()
			if scenario != "commit" {
				if moveErr == nil || oldCount != 1 || newCount != wantExisting {
					t.Fatalf("rejected transfer mutated enrollment: old=%d new=%d err=%v", oldCount, newCount, moveErr)
				}
				if scenario != "failed destination write" && !errors.Is(moveErr, ErrReminderPermission) {
					t.Fatal("expected a generic permission failure", moveErr)
				}
				return
			}
			if moveErr != nil || oldCount != 0 || newCount != 1 {
				t.Fatalf("move did not commit exactly once: old=%d new=%d err=%v", oldCount, newCount, moveErr)
			}
			if err := service.moveAppleReminderEnrollment(public, actors[1], grant, proof); !errors.Is(err, ErrReminderPermission) {
				t.Fatal("same transfer replay was not rejected", err)
			}
			_, err = service.submitClaimedReminder(ctx, delivery, dispatch, claimedTag, func(call context.Context, _ notifications.Delivery) notifications.Result {
				release, allowed := notifications.BeginSubmission(call)
				release()
				if allowed {
					t.Fatal("retired source claim reached the provider")
				}
				return notifications.Result{State: notifications.Permanent}
			})
			if err != nil {
				t.Fatal(err)
			}
			var dstCipher []byte
			if err := s.SQL.QueryRow("SELECT token_cipher FROM reminder_installations WHERE family_id=?", release).Scan(&dstCipher); err != nil {
				t.Fatal(err)
			}
			opened, err := service.vault.Open(nil, nil, dstCipher, []byte(owner+":"+release+":apns"))
			if err != nil || !bytes.Equal(opened, []byte(value)) || bytes.Equal(dstCipher, cipher) {
				t.Fatal("destination lacks a new authenticated ciphertext", err)
			}
			// A compatible recovery build can use a separate fresh proof in reverse.
			reverse := appleReminderHandoff{
				sourceFamily: release, sourceSeal: sha256.Sum256(dstCipher), sourceRevision: 1,
				destinationFamily: pilot, destinationLane: "app", destinationRevision: 1,
				incarnation: owner, challenge: [32]byte{4, 5, 6}, deadline: at.Add(time.Minute),
			}
			if err := service.moveAppleReminderEnrollment(ctx, actors[0], reverse, prove(reverse)); err != nil {
				t.Fatal("verified reverse handoff failed", err)
			}
			read()
			if oldCount != 1 || newCount != 0 {
				t.Fatalf("reverse move left old=%d new=%d", oldCount, newCount)
			}
			if err := service.moveAppleReminderEnrollment(public, actors[1], grant, proof); !errors.Is(err, ErrReminderPermission) {
				t.Fatal("original proof revived the enrollment after rollback", err)
			}
		})
	}
}
