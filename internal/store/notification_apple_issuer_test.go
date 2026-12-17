package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAppleReminderHandoffRejectsStaleConsent(t *testing.T) {
	for _, scope := range []string{"device", "preference", "source preference"} {
		t.Run(scope, func(t *testing.T) {
			ctx := t.Context()
			s, service, actors, _ := reminderDispatchFixture(t, 2)
			const pilot = "00000000000000000000000000000001"
			const release = "00000000000000000000000000000002"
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
			actor := actors[1]
			actor.SessionHash = strings.Repeat("d", 64)
			minimisationSQL(t, s, "INSERT INTO sessions(hash,user_id,expires_unix) SELECT ?,user_id,expires_unix FROM sessions WHERE hash=?", actor.SessionHash, actors[1].SessionHash)
			minimisationSQL(t, s, "INSERT INTO native_accesses(hash,family_id) VALUES(?,?)", actor.SessionHash, release)
			prefs := ReminderPreferences{Zone: "Europe/Brussels", Current: true}
			if _, err := service.SetPreferences(public, actor, prefs); err != nil {
				t.Fatal(err)
			}
			token := strings.Repeat("b9", 32)
			if err := service.Register(ctx, actors[0], pilot, "ios", "apns", token, true); err != nil {
				t.Fatal(err)
			}
			device := AppleReminderDevice{
				Device:               sha256.Sum256([]byte("disposable app attestation key")),
				Build:                sha256.Sum256([]byte("signed public fixture")),
				NotificationsAllowed: true,
			}
			source := appleReminderAuthority{
				actor: actors[0], family: pilot, device: device.Device,
				build: sha256.Sum256([]byte("signed Pilot fixture")), consent: appleReminderConsent{preference: 1},
			}
			prepared, err := service.prepareAppleReminderHandoff(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			changeConsent := func() {
				t.Helper()
				if scope == "source preference" {
					// Retain the source ciphertext and claimed row so only
					// the persisted withdrawal revisions can deny this move.
					for _, enabled := range []bool{true, false} {
						minimisationSQL(t, s, "UPDATE reminder_preferences SET advance_enabled=? WHERE public_app=0", enabled)
					}
					return
				}
				if scope == "device" {
					if err := service.Unregister(public, actor, release, "ios"); err != nil {
						t.Fatal(err)
					}
					return
				}
				for _, next := range []ReminderPreferences{{Zone: prefs.Zone}, prefs} {
					if _, err := service.SetPreferences(public, actor, next); err != nil {
						t.Fatal(err)
					}
				}
			}
			exchange := func(action string, fields AppleReminderActionInput, withdraw bool) (AppleReminderExchangeResult, error) {
				t.Helper()
				bootstrap, err := service.IssueAppleReminderBootstrap(public, actor, release, PublicNativeLane,
					AppleReminderBootstrapInput{Operation: action, AppleReminderActionInput: fields})
				if err != nil {
					t.Fatal(err)
				}
				verify := func(context.Context, AppleReminderVerification) (AppleReminderDevice, error) {
					if withdraw {
						changeConsent()
					}
					return device, nil
				}
				return service.ExchangeAppleReminder(public, verify, actor, release, PublicNativeLane, action,
					AppleReminderExchangeInput{Bootstrap: bootstrap.Bootstrap, Attestation: "dGVzdA==", AppleReminderActionInput: fields})
			}
			issue := AppleReminderActionInput{Ticket: prepared.Ticket}
			if scope == "source preference" {
				issue = AppleReminderActionInput{SourceReference: prepared.SourceReference}
			}
			if result, err := exchange("issue", issue, true); !errors.Is(err, ErrReminderPermission) || result.Challenge != nil {
				t.Fatal("pre-withdrawal assertion issued a new handoff challenge", err)
			}
			if scope == "source preference" {
				if _, err := exchange("issue", issue, false); !errors.Is(err, ErrReminderPermission) {
					t.Fatal("a fresh assertion revived an old source reference after withdrawal", err)
				}
				prepared, err = service.prepareAppleReminderHandoff(ctx, source)
				if err != nil {
					t.Fatal(err)
				}
				issue.SourceReference = prepared.SourceReference
			}
			result, err := exchange("issue", issue, false)
			if err != nil || result.Challenge == nil {
				t.Fatal("fresh destination consent rejected an unclaimed ticket", err)
			}
			nonce, err := hex.DecodeString(result.Challenge.Challenge)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := hex.DecodeString(token)
			if err != nil {
				t.Fatal(err)
			}
			mac := hmac.New(sha256.New, raw)
			mac.Write([]byte("mychef-apns-handoff-v1\x00" + release + "\x00"))
			mac.Write(nonce)
			complete := AppleReminderActionInput{Attempt: result.Challenge.Attempt, Proof: base64.StdEncoding.EncodeToString(mac.Sum(nil))}
			if _, err := exchange("complete", complete, true); !errors.Is(err, ErrReminderPermission) {
				t.Fatal("pre-withdrawal assertion completed the handoff", err)
			}
			for _, action := range []string{"issue", "complete"} {
				fields := complete
				if action == "issue" {
					fields = issue
				}
				if _, err := exchange(action, fields, false); !errors.Is(err, ErrReminderPermission) {
					t.Fatal("withdrawal left the old attempt usable after fresh verification", action, err)
				}
			}
			if current, err := service.Preferences(ctx, actors[0], pilot); err != nil || !current.DeviceEnabled {
				t.Fatal("withdrawal unexpectedly retired the remaining opted-in source enrollment", err)
			}
		})
	}
}

func TestAppleReminderHandoffRecoversAfterSourceRevocation(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		sourceOptOut bool
		pruneClaim   bool
		committed    bool
	}{
		{name: "revoked source"},
		{name: "source device opted out", sourceOptOut: true},
		{name: "source opted out after claim pruning", sourceOptOut: true, pruneClaim: true},
		{name: "committed destination opted out", committed: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			s, service, actors, advance := reminderDispatchFixture(t, 4)
			const pilot = "00000000000000000000000000000001"
			const release = "00000000000000000000000000000002"
			const replacement = "00000000000000000000000000000003"
			const unrelated = "00000000000000000000000000000004"
			at := service.now()
			if _, err := s.SetNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
				t.Fatal(err)
			}
			public := WithPublicNativeIdentityAuthority(ctx, 1, 0)
			minimisationSQL(t, s, "DELETE FROM reminder_installations WHERE family_id IN (?,?)", pilot, release)
			minimisationSQL(t, s, "UPDATE native_families SET identity_lane='app',identity_revision=1,platform='ios' WHERE id IN (?,?,?)", pilot, replacement, unrelated)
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
			token := strings.Repeat("b9", 32)
			if err := service.Register(ctx, actors[0], pilot, "ios", "apns", token, true); err != nil {
				t.Fatal(err)
			}
			device := sha256.Sum256([]byte("disposable app attestation key"))
			source := appleReminderAuthority{actor: actors[0], family: pilot, lane: "app", device: device,
				build: sha256.Sum256([]byte("signed Pilot fixture")), consent: appleReminderConsent{preference: 1}}
			target := appleReminderAuthority{actor: actors[1], family: release, lane: PublicNativeLane, device: device,
				build: sha256.Sum256([]byte("signed public fixture")), consent: appleReminderConsent{preference: 1}}
			returning := source
			returning.actor, returning.family = actors[2], replacement
			prepared, err := service.prepareAppleReminderHandoff(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			issued, err := service.issueAppleReminderHandoff(public, target, AppleReminderActionInput{SourceReference: prepared.SourceReference})
			if err != nil {
				t.Fatal(err)
			}

			other := source
			other.actor, other.family = actors[3], unrelated
			if err := service.Register(ctx, other.actor, other.family, "ios", "apns", strings.Repeat("c4", 32), true); err != nil {
				t.Fatal(err)
			}
			unrelatedPreparation, err := service.prepareAppleReminderHandoff(ctx, other)
			if err != nil {
				t.Fatal(err)
			}
			minimisationSQL(t, s, "DELETE FROM native_families WHERE id=?", unrelated)
			if _, err := service.cancelAppleReminderTransfer(ctx, returning, issued.Attempt, unrelatedPreparation.SourceReference,
				issued.DestinationReference); !errors.Is(err, ErrReminderPermission) {
				t.Fatal("mixed source histories cancelled an unrelated attempt", err)
			}
			if scenario.committed {
				nonce, err := hex.DecodeString(issued.Challenge)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := hex.DecodeString(token)
				if err != nil {
					t.Fatal(err)
				}
				mac := hmac.New(sha256.New, raw)
				mac.Write([]byte("mychef-apns-handoff-v1\x00" + release + "\x00"))
				mac.Write(nonce)
				if err := service.completeAppleReminderHandoff(public, target, issued.Attempt, mac.Sum(nil)); err != nil {
					t.Fatal("mismatched cancellation disturbed the live exact attempt", err)
				}
				if err := service.Unregister(public, actors[1], release, "ios"); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.pruneClaim {
				advance(time.Unix(issued.ExpiresAt, 0).Add(time.Second))
				if err := service.evaluateReminderPreferences(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.sourceOptOut {
				if err := service.Unregister(ctx, source.actor, source.family, "ios"); err != nil {
					t.Fatal(err)
				}
			} else {
				minimisationSQL(t, s, "DELETE FROM native_families WHERE id=?", pilot)
			}
			cancel := func() (bool, error) {
				return service.cancelAppleReminderTransfer(ctx, returning, issued.Attempt, prepared.SourceReference, issued.DestinationReference)
			}
			if scenario.committed {
				if _, err := cancel(); !errors.Is(err, ErrReminderPermission) {
					t.Fatal("withdrawal erased the witness of a committed attempt", err)
				}
				return
			}
			for range 2 {
				if same, err := cancel(); err != nil || same {
					t.Fatal("same-account replacement could not settle the never-committed transfer after source revocation", err)
				}
			}
			if err := service.Register(ctx, returning.actor, returning.family, "ios", "apns", token, true); err != nil {
				t.Fatal(err)
			}
			next, err := service.prepareAppleReminderHandoff(ctx, returning)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.issueAppleReminderHandoff(public, target, AppleReminderActionInput{SourceReference: next.SourceReference}); err != nil {
				t.Fatal("a new exact attempt could not replace the cancelled witness", err)
			}
			if _, err := cancel(); !errors.Is(err, ErrReminderPermission) {
				t.Fatal("a retired receipt accepted the newer attempt's witness", err)
			}
			minimisationSQL(t, s, "DELETE FROM native_families WHERE id=?", release)
			if _, err := cancel(); !errors.Is(err, ErrReminderPermission) {
				t.Fatal("missing destination witness was treated as safe", err)
			}
		})
	}
}

func TestAppleReminderIssuerBindsDeviceAndPreservesLostResult(t *testing.T) {
	ctx := t.Context()
	s, service, actors, advance := reminderDispatchFixture(t, 3)
	const pilot = "00000000000000000000000000000001"
	const release = "00000000000000000000000000000002"
	const recovery = "00000000000000000000000000000003"
	token := strings.Repeat("b9", 32)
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
	minimisationSQL(t, s, "UPDATE native_families SET identity_lane='app',identity_revision=1,platform='ios' WHERE id=?", recovery)
	for _, lane := range []string{"app", PublicNativeLane} {
		if err := service.SetIdentityProviderRoute(lane, "production", func(provider string) bool { return provider == "apns" }); err != nil {
			t.Fatal(err)
		}
	}
	prefs := ReminderPreferences{Zone: "Europe/Brussels", Current: true}
	if _, err := service.SetPreferences(public, actors[1], prefs); err != nil {
		t.Fatal(err)
	}
	if err := service.Register(ctx, actors[0], pilot, "ios", "apns", token, true); err != nil {
		t.Fatal(err)
	}
	device := sha256.Sum256([]byte("disposable app attestation key"))
	source := appleReminderAuthority{actor: actors[0], family: pilot, device: device, build: sha256.Sum256([]byte("signed Pilot fixture")), consent: appleReminderConsent{preference: 1}}
	target := appleReminderAuthority{actor: actors[1], family: release, device: device, build: sha256.Sum256([]byte("signed public fixture")), consent: appleReminderConsent{preference: 1}}
	prepared, err := service.prepareAppleReminderHandoff(ctx, source)
	if err != nil || len(prepared.Ticket) != 64 || prepared.SourceReference == "" {
		t.Fatal("source preparation failed", err)
	}
	if err := service.Register(ctx, actors[0], pilot, "ios", "apns", token, true); err != nil {
		t.Fatal(err)
	}
	otherDevice := target
	otherDevice.device[0] ^= 128
	if _, err := service.issueAppleReminderHandoff(public, otherDevice, AppleReminderActionInput{Ticket: prepared.Ticket}); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("a different device claimed the handoff", err)
	}
	if _, err := service.issueAppleReminderHandoff(ctx, target, AppleReminderActionInput{Ticket: prepared.Ticket}); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("public challenge was issued without its authenticated ingress policy", err)
	}
	if err := service.Register(public, actors[1], release, "ios", "apns", strings.Repeat("c7", 32), true); err != nil {
		t.Fatal(err)
	}
	if _, err := service.issueAppleReminderHandoff(public, target, AppleReminderActionInput{Ticket: prepared.Ticket}); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("challenge was issued for an already active destination", err)
	}
	if err := service.Unregister(public, actors[1], release, "ios"); err != nil {
		t.Fatal(err)
	}
	target.consent.device++
	issued, err := service.issueAppleReminderHandoff(public, target, AppleReminderActionInput{Ticket: prepared.Ticket})
	if err != nil || issued.DestinationFamily != release || issued.DestinationLane != PublicNativeLane || issued.ExpiresAt <= at.Unix() || issued.ServerTime != at.Unix() {
		t.Fatal("could not issue the bound challenge", err)
	}
	advance(at.Add(30 * time.Second))
	retry, err := service.issueAppleReminderHandoff(public, target, AppleReminderActionInput{Ticket: prepared.Ticket})
	if err != nil || retry.ServerTime != at.Add(30*time.Second).Unix() {
		t.Fatal("retry did not return the current server time with its original deadline", err)
	}
	retry.ServerTime = issued.ServerTime
	if retry.DestinationReference == "" {
		t.Fatal("duplicate response omitted its independently sealed reference")
	}
	retry.DestinationReference = issued.DestinationReference
	if retry != issued {
		t.Fatal("same authenticated challenge retry changed the permit")
	}
	advance(at)
	otherBuild := target
	otherBuild.build[0] ^= 128
	if _, err := service.issueAppleReminderHandoff(public, otherBuild, AppleReminderActionInput{Ticket: prepared.Ticket}); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("another build claimed an issued challenge", err)
	}
	old := issued
	advance(time.Unix(old.ExpiresAt, 0).Add(time.Second))
	if _, err := service.issueAppleReminderHandoff(public, target, AppleReminderActionInput{Ticket: prepared.Ticket}); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("expired ticket could still issue a challenge", err)
	}
	renew := AppleReminderActionInput{SourceReference: prepared.SourceReference, Attempt: old.Attempt}
	if _, err := service.issueAppleReminderHandoff(public, otherDevice, renew); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("another key could use the delayed source reference", err)
	}
	issued, err = service.issueAppleReminderHandoff(public, target, renew)
	if err != nil || issued.Attempt == old.Attempt || issued.Supersedes != old.Attempt ||
		issued.ExpiresAt != time.Unix(old.ExpiresAt, 0).Add(time.Second+appleReminderHandoffTTL).Unix() {
		t.Fatal("delayed source did not mint an exact new attempt and bounded lease", err)
	}
	advance(time.Unix(old.ExpiresAt, 0).Add(2 * time.Second))
	retry, err = service.issueAppleReminderHandoff(public, target, renew)
	if err != nil || retry.Attempt != issued.Attempt || retry.ExpiresAt != issued.ExpiresAt || retry.Supersedes != old.Attempt {
		t.Fatal("retry replaced or extended the new attempt", err)
	}
	if _, err := service.issueAppleReminderHandoff(public, otherBuild, renew); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("another build could replace a live renewed attempt", err)
	}
	nonce, err := hex.DecodeString(issued.Challenge)
	if err != nil || len(nonce) != 32 {
		t.Fatal("invalid challenge encoding", err)
	}
	raw, err := hex.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, raw)
	mac.Write([]byte("mychef-apns-handoff-v1\x00" + release + "\x00"))
	mac.Write(nonce)
	proof := mac.Sum(nil)
	rollbackAt := time.Unix(old.ExpiresAt, 0).Add(-time.Second)
	oldNonce, err := hex.DecodeString(old.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	mac.Reset()
	mac.Write([]byte("mychef-apns-handoff-v1\x00" + release + "\x00"))
	mac.Write(oldNonce)
	advance(rollbackAt)
	if err := service.completeAppleReminderHandoff(public, target, old.Attempt, mac.Sum(nil)); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("clock rollback revived a superseded attempt", err)
	}
	advance(time.Unix(issued.ServerTime, 0).Add(2 * time.Second))
	pilotRecovery := appleReminderAuthority{actor: actors[2], family: recovery, device: device, build: source.build,
		consent: appleReminderConsent{preference: 1}}
	if _, err := service.issueAppleReminderHandoff(ctx, pilotRecovery, AppleReminderActionInput{SourceReference: issued.DestinationReference}); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("future destination reference moved an uncommitted source", err)
	}

	if err := service.completeAppleReminderHandoff(public, otherBuild, issued.Attempt, proof); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("wrong signed build completed the exchange", err)
	}
	if ok, err := service.appleReminderHandoffConfirmed(public, target, issued.Attempt); ok || !errors.Is(err, ErrReminderPermission) {
		t.Fatal("an incomplete exchange appeared successful", err)
	}
	incorrect := append([]byte(nil), proof...)
	incorrect[0] ^= 128
	if err := service.completeAppleReminderHandoff(public, target, issued.Attempt, incorrect); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("invalid proof was accepted", err)
	}
	minimisationSQL(t, s, `CREATE TRIGGER reject_handoff_receipt BEFORE INSERT ON reminder_apple_handoff_receipts
BEGIN SELECT RAISE(ABORT,'injected receipt failure'); END`)
	if err := service.completeAppleReminderHandoff(public, target, issued.Attempt, proof); err == nil {
		t.Fatal("injected receipt failure did not fail the transfer")
	}
	if current, err := service.Preferences(ctx, actors[0], pilot); err != nil || !current.DeviceEnabled {
		t.Fatal("receipt failure retired the source", err)
	}
	minimisationSQL(t, s, "DROP TRIGGER reject_handoff_receipt")
	if same, err := service.cancelAppleReminderTransfer(ctx, pilotRecovery, issued.Attempt, prepared.SourceReference, issued.DestinationReference); err != nil || same {
		t.Fatal("a replacement session in the original lane could not close the uncommitted attempt", err)
	}
	if same, err := service.cancelAppleReminderTransfer(ctx, source, issued.Attempt, prepared.SourceReference, issued.DestinationReference); err != nil || !same {
		t.Fatal("the original family could not read back the completed cancellation", err)
	}
	if err := service.completeAppleReminderHandoff(public, target, issued.Attempt, proof); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("the cancelled attempt could still complete", err)
	}
	cancelled := issued.Attempt
	issued, err = service.issueAppleReminderHandoff(public, target, AppleReminderActionInput{
		SourceReference: prepared.SourceReference, Attempt: cancelled,
	})
	if err != nil || issued.Supersedes != cancelled {
		t.Fatal("a fresh explicit attempt did not follow cancellation", err)
	}
	nonce, err = hex.DecodeString(issued.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	mac.Reset()
	mac.Write([]byte("mychef-apns-handoff-v1\x00" + release + "\x00"))
	mac.Write(nonce)
	proof = mac.Sum(nil)
	if err := service.completeAppleReminderHandoff(public, target, issued.Attempt, proof); err != nil {
		t.Fatal("valid handoff did not commit", err)
	}
	if _, err := service.cancelAppleReminderTransfer(ctx, source, issued.Attempt, prepared.SourceReference, issued.DestinationReference); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("source cancellation could rewind a committed transfer", err)
	}
	if inverse, err := service.issueAppleReminderHandoff(ctx, pilotRecovery, AppleReminderActionInput{SourceReference: issued.DestinationReference}); err != nil ||
		inverse.DestinationFamily != recovery || inverse.DestinationLane != "app" {
		t.Fatal("pre-commit saved reference could not issue direct inverse after commit", err)
	}
	restarted, err := NewReminderSettings(s, service.key, service.read, service.now)
	if err != nil {
		t.Fatal(err)
	}
	for _, lane := range []string{"app", PublicNativeLane} {
		if err := restarted.SetIdentityProviderRoute(lane, "production", func(provider string) bool { return provider == "apns" }); err != nil {
			t.Fatal(err)
		}
	}
	service = restarted
	if ok, err := service.appleReminderHandoffConfirmed(public, target, issued.Attempt); !ok || err != nil {
		t.Fatal("lost response could not be reconciled", err)
	}
	if err := service.Register(public, actors[1], release, "ios", "apns", token, true); err != nil {
		t.Fatal(err)
	}
	if ok, err := service.appleReminderHandoffConfirmed(public, target, issued.Attempt); !ok || err != nil {
		t.Error("unchanged registration refresh lost the completed result", err)
	}
	minimisationSQL(t, s, "DELETE FROM native_families WHERE id=?", pilot)
	if ok, err := service.appleReminderHandoffConfirmed(public, target, issued.Attempt); !ok || err != nil {
		t.Error("source-family revocation lost the destination result", err)
	}
	if err := service.completeAppleReminderHandoff(public, target, issued.Attempt, proof); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("successful proof was accepted twice", err)
	}
	if ok, err := service.appleReminderHandoffConfirmed(public, otherDevice, issued.Attempt); ok || !errors.Is(err, ErrReminderPermission) {
		t.Fatal("another device read the completion", err)
	}
	advance(time.Unix(issued.ExpiresAt, 0).Add(time.Minute))
	if err := service.evaluateReminderPreferences(ctx); err != nil {
		t.Fatal(err)
	}
	digest, err := appleCallbackDigest([]byte(token))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := service.appleReminderHandoffConfirmed(public, target, issued.Attempt); ok || !errors.Is(err, ErrReminderPermission) {
		t.Fatal("the expired conventional receipt remained valid", err)
	}
	if ok, reverse, err := service.appleReminderHandoffCurrent(public, target, issued.Attempt, digest, issued.RecoveryProof); !ok || reverse == "" || err != nil {
		t.Fatal("current destination lost its readback after receipt pruning", err)
	}
	prefs.Zone = "UTC"
	if _, err := service.SetPreferences(public, actors[1], prefs); err != nil {
		t.Fatal(err)
	}
	if current, err := service.Preferences(public, actors[1], release); err != nil || !current.DeviceEnabled {
		t.Fatal("time-zone update unexpectedly withdrew the current enrollment", err)
	}
	if ok, _, err := service.appleReminderHandoffCurrent(public, target, issued.Attempt, digest, issued.RecoveryProof); !ok || err != nil {
		t.Fatal("time-zone update stranded the current destination", err)
	}
	otherDigest := digest
	otherDigest[0] ^= 128
	if ok, _, err := service.appleReminderHandoffCurrent(public, target, issued.Attempt, otherDigest, issued.RecoveryProof); ok || !errors.Is(err, ErrReminderPermission) {
		t.Fatal("another callback inherited readback", err)
	}
	if ok, _, err := service.appleReminderHandoffCurrent(public, otherDevice, issued.Attempt, digest, issued.RecoveryProof); ok || !errors.Is(err, ErrReminderPermission) {
		t.Fatal("another device inherited readback", err)
	}
	for _, next := range []ReminderPreferences{{Zone: prefs.Zone}, prefs} {
		if _, err := service.SetPreferences(public, actors[1], next); err != nil {
			t.Fatal(err)
		}
	}
	if err := service.Register(public, actors[1], release, "ios", "apns", token, true); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := service.appleReminderHandoffCurrent(public, target, issued.Attempt, digest, issued.RecoveryProof); ok || !errors.Is(err, ErrReminderPermission) {
		t.Fatal("account opt-in revived readback after consent withdrawal", err)
	}
	if err := service.Unregister(public, actors[1], release, "ios"); err != nil {
		t.Fatal(err)
	}
	if err := service.Register(public, actors[1], release, "ios", "apns", token, true); err != nil {
		t.Fatal(err)
	}
	if ok, err := service.appleReminderHandoffConfirmed(public, target, issued.Attempt); ok || !errors.Is(err, ErrReminderPermission) {
		t.Fatal("another enrollment inherited an old result", err)
	}
	if ok, _, err := service.appleReminderHandoffCurrent(public, target, issued.Attempt, digest, issued.RecoveryProof); ok || !errors.Is(err, ErrReminderPermission) {
		t.Fatal("a new enrollment inherited readback after withdrawal", err)
	}
	advance(time.Unix(issued.ExpiresAt, 0).Add(time.Minute))
	if err := service.evaluateReminderPreferences(ctx); err != nil {
		t.Fatal(err)
	}
	var outstanding int
	if err := s.SQL.QueryRow("SELECT (SELECT count(*) FROM reminder_apple_handoffs)+(SELECT count(*) FROM reminder_apple_handoff_receipts)").Scan(&outstanding); err != nil || outstanding != 0 {
		t.Fatal("the expired lease was retained", err)
	}
	// This fixture has since re-enrolled Public after both withdrawal tests.
	// Its new source reference must be the one used for delayed reverse transfer.
	target.consent = appleReminderConsent{preference: 4, device: 2}
	reverse, err := service.prepareAppleReminderHandoff(public, target)
	if err != nil {
		t.Fatal("could not prepare an eligible Public source for reverse transfer", err)
	}
	advance(service.now().Add(appleReminderHandoffTTL + time.Minute))
	if _, err := service.issueAppleReminderHandoff(ctx, pilotRecovery, AppleReminderActionInput{Ticket: reverse.Ticket}); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("expired reverse ticket was still accepted", err)
	}
	reverseAttempt, err := service.issueAppleReminderHandoff(ctx, pilotRecovery, AppleReminderActionInput{SourceReference: reverse.SourceReference})
	if err != nil || reverseAttempt.DestinationFamily != recovery || reverseAttempt.DestinationLane != "app" {
		t.Fatal("delayed reverse transfer did not bind the exact Pilot family", err)
	}
	reverseNonce, err := hex.DecodeString(reverseAttempt.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	mac.Reset()
	mac.Write([]byte("mychef-apns-handoff-v1\x00" + recovery + "\x00"))
	mac.Write(reverseNonce)
	if err := service.completeAppleReminderHandoff(ctx, pilotRecovery, reverseAttempt.Attempt, mac.Sum(nil)); err != nil {
		t.Fatal("reverse transfer did not move the validated current callback", err)
	}
	if current, err := service.Preferences(ctx, actors[2], recovery); err != nil || !current.DeviceEnabled {
		t.Fatal("reverse destination did not become active", err)
	}
	if previous, err := service.Preferences(public, actors[1], release); err != nil || previous.DeviceEnabled {
		t.Fatal("reverse transfer left the previous sender active", err)
	}
}
