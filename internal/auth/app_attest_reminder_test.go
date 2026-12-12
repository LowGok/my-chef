package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/store"
)

func TestAppAttestReminderUsesDurableKeyAndCurrentBuildProof(t *testing.T) {
	s := openPasswordTestStore(t)
	m := New(s)
	owner := usernamePolicyRegister(t, m, "attested-reminder@example.test", "testreminder")
	at := time.Now()
	if err := s.DB.Model(&store.User{}).Where("user_id=?", owner.ID).Update("email_verified_at", at.Unix()).Error; err != nil {
		t.Fatal(err)
	}
	policy, err := s.SetPublicNativeIdentityPolicy(t.Context(), 0, true, 0, at)
	if err != nil {
		t.Fatal(err)
	}
	lane := store.PublicNativeLane
	ctx := WithNativeIdentityPolicy(WithNativeIdentity(t.Context(), lane), policy.Revision, 0)
	ctx = store.WithPublicNativeIdentityAuthority(ctx, policy.Revision, 0)
	guest, err := m.NativeStart(ctx, "ios")
	if err != nil {
		t.Fatal(err)
	}
	install, err := m.NativeLoad(ctx, guest.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	_, anchor, err := m.LoginSession(ctx, owner.Email, "synthetic pantry account password", guest.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	session, err := m.NativeBind(ctx, anchor, "ios", install.FamilyID)
	if err != nil {
		t.Fatal(err)
	}
	family, err := m.NativeLoad(ctx, session.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	actor := store.PersonalActor{Native: true, UserID: owner.ID, SessionHash: Hash(session.AccessToken)}
	seal := sha256.Sum256([]byte("fixture token seal"))
	serviceTime := at
	settings, err := store.NewReminderSettings(s, seal[:], store.EntitlementReader(store.FixtureEntitlementLease{}, nil), func() time.Time { return serviceTime })
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.SetIdentityProviderRoute(lane, "production", func(provider string) bool { return provider == "apns" }); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SetPreferences(ctx, actor, store.ReminderPreferences{Zone: "Europe/Brussels", Current: true}); err != nil {
		t.Fatal(err)
	}
	// The disposable installation acts as the already opted-in source. No provider is contacted.
	if err := settings.Register(ctx, actor, family.FamilyID, "ios", "apns", strings.Repeat("12", 32), true); err != nil {
		t.Fatal(err)
	}
	bootstrap := func(operation string, fields ...store.AppleReminderActionInput) (store.AppleReminderBootstrap, [32]byte) {
		t.Helper()
		input := store.AppleReminderBootstrapInput{Operation: operation}
		if len(fields) != 0 {
			input.AppleReminderActionInput = fields[0]
		}
		challenge, err := settings.IssueAppleReminderBootstrap(ctx, actor, family.FamilyID, lane, input)
		if err != nil {
			t.Fatal(err)
		}
		hash, err := base64.StdEncoding.DecodeString(challenge.ClientDataHash)
		if err != nil || len(hash) != 32 {
			t.Fatal("invalid fixture challenge", err)
		}
		return challenge, [32]byte(hash)
	}
	enrollment := func(t *testing.T) (store.AppleReminderBootstrap, appAttestFixture) {
		t.Helper()
		key := appAttestFixtureKey(t)
		id := appAttestFixtureKeyID(t, key)
		challenge, hash := bootstrap("enroll", store.AppleReminderActionInput{EnrollmentKey: hex.EncodeToString(id[:])})
		return challenge, newAppAttestFixtureForKey(t, hash, key)
	}
	enroll, f := enrollment(t)
	core, err := newAppAttestVerifier(f.root, appAttestFixtureID, true)
	if err != nil {
		t.Fatal(err)
	}
	artifact := sha256.Sum256([]byte("disposable signed build receipt"))
	construct := func(build AppleReminderBuild) store.AppleReminderVerifier {
		t.Helper()
		verify, err := newAppleReminderVerifier(settings, core, []AppleReminderBuild{build}, func() time.Time { return f.now })
		if err != nil {
			t.Fatal(err)
		}
		return verify
	}
	build := AppleReminderBuild{Lane: lane, Category: 4, BundleVersion: "42", Artifact: artifact}
	verify := construct(build)
	ambiguous := build
	ambiguous.Lane = "app"
	ambiguous.Artifact = sha256.Sum256([]byte("disposable different artifact for the same signed release"))
	if _, err := newAppleReminderVerifier(settings, core, []AppleReminderBuild{build, ambiguous},
		func() time.Time { return f.now }); !errors.Is(err, ErrAppAttest) {
		t.Fatal("identical signed fields identify two different approved builds", err)
	}
	exchange := func(verifier store.AppleReminderVerifier, operation string, challenge store.AppleReminderBootstrap, object []byte) (store.AppleReminderExchangeResult, error) {
		t.Helper()
		evidence := append(append([]byte(nil), f.keyID[:]...), object...)
		fields := store.AppleReminderActionInput{}
		if operation == "enroll" {
			fields.EnrollmentKey = hex.EncodeToString(f.keyID[:])
		}
		return settings.ExchangeAppleReminder(ctx, verifier, actor, family.FamilyID, lane, operation,
			store.AppleReminderExchangeInput{Bootstrap: challenge.Bootstrap, Attestation: base64.StdEncoding.EncodeToString(evidence), AppleReminderActionInput: fields})
	}
	recovery := func(challenge store.AppleReminderBootstrap, key [32]byte) store.AppleReminderEnrollmentRecovery {
		return store.AppleReminderEnrollmentRecovery{Bootstrap: challenge.Bootstrap,
			EnrollmentKey: hex.EncodeToString(key[:]), Receipt: challenge.EnrollmentReceipt}
	}
	enrolled, err := exchange(verify, "enroll", enroll, f.attestation)
	if err != nil || enrolled != (store.AppleReminderExchangeResult{}) {
		t.Fatal("valid enrollment must provision a key without issuing handoff authority", err)
	}
	if _, err := exchange(verify, "enroll", enroll, f.attestation); !errors.Is(err, store.ErrReminderPermission) {
		t.Fatal("enrollment bootstrap was reusable", err)
	}
	input := recovery(enroll, f.keyID)
	found, err := settings.RecoverAppleReminderEnrollment(ctx, actor, family.FamilyID, lane, input)
	if err != nil || !found {
		t.Fatal("committed key could not be recovered after a lost reply", err)
	}
	input.EnrollmentKey = strings.Repeat("a", 64)
	if _, err := settings.RecoverAppleReminderEnrollment(ctx, actor, family.FamilyID, lane, input); !errors.Is(err, store.ErrReminderPermission) {
		t.Fatal("changing the key returned a recovery result", err)
	}
	for name, exercise := range map[string]struct {
		build    AppleReminderBuild
		optedIn  bool
		metadata bool
	}{
		"wrong signing channel": {AppleReminderBuild{Lane: lane, Category: 2, BundleVersion: "42", Artifact: artifact}, true, true},
		"wrong signed build":    {AppleReminderBuild{Lane: lane, Category: 4, BundleVersion: "41", Artifact: artifact}, true, true},
		"wrong admission lane":  {AppleReminderBuild{Lane: "app", Category: 2, BundleVersion: "42", Artifact: artifact}, true, true},
		"legacy signing data":   {build, true, false},
		"unsigned opt-in":       {build, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			challenge, hash := bootstrap("prepare")
			flags := byte(0)
			if exercise.metadata {
				flags = 0xc0
			}
			if exercise.optedIn {
				hash = appleReminderOptInHash(hash)
			}
			assertion := f.assertion(t, hash, 1, flags, exercise.metadata, true)
			if _, err := exchange(construct(exercise.build), "prepare", challenge, assertion); !errors.Is(err, store.ErrReminderPermission) {
				t.Fatal("invalid release evidence authorized a handoff", err)
			}
		})
	}
	challenge, hash := bootstrap("prepare")
	prepared, err := exchange(verify, "prepare", challenge, f.assertion(t, appleReminderOptInHash(hash), 1, 0xc0, true, true))
	if err != nil || len(prepared.Ticket) != 64 {
		t.Fatal("valid signed proof did not issue the handoff ticket", err)
	}
	challenge, hash = bootstrap("prepare")
	if _, err := exchange(verify, "prepare", challenge, f.assertion(t, appleReminderOptInHash(hash), 1, 0xc0, true, true)); !errors.Is(err, store.ErrReminderPermission) {
		t.Fatal("same signed counter accepted against a fresh challenge", err)
	}

	freshBytes := bytes.Repeat([]byte{0xab}, 32)
	fresh := hex.EncodeToString(freshBytes)
	freshDigest := sha256.Sum256(append([]byte("mychef-apns-callback-v1\x00"), freshBytes...))
	fields := store.AppleReminderActionInput{CallbackDigest: hex.EncodeToString(freshDigest[:])}
	freshAction := func(operation string, counter uint32, callback string) (store.AppleReminderExchangeResult, error) {
		t.Helper()
		challenge, hash := bootstrap(operation, fields)
		object := f.assertion(t, appleReminderOptInHash(hash), counter, 0xc0, true, true)
		evidence := append(append([]byte(nil), f.keyID[:]...), object...)
		return settings.ExchangeAppleReminder(ctx, verify, actor, family.FamilyID, lane, operation,
			store.AppleReminderExchangeInput{Bootstrap: challenge.Bootstrap, Attestation: base64.StdEncoding.EncodeToString(evidence),
				AppleReminderActionInput: fields, Callback: callback})
	}
	if _, err := freshAction("reserve", 2, fresh); !errors.Is(err, store.ErrReminderInput) {
		t.Fatal("reservation accepted callback bytes instead of only a digest", err)
	}
	reserved, err := freshAction("reserve", 2, "")
	if err != nil || reserved.Registration == nil || len(reserved.Registration.Permit) != 64 {
		t.Fatal("valid signed proof did not issue a bounded fresh reservation", err)
	}
	fields.Permit = reserved.Registration.Permit
	if _, err := freshAction("register", 3, strings.Repeat("12", 32)); !errors.Is(err, store.ErrReminderInput) {
		t.Fatal("signed reserve allowed a different callback at registration", err)
	}
	if _, err := freshAction("register", 3, fresh); err != nil {
		t.Fatal("reserved fresh callback could not be registered", err)
	}
	if _, err := freshAction("register", 4, fresh); !errors.Is(err, store.ErrReminderPermission) {
		t.Fatal("fresh reservation replay accepted a later assertion", err)
	}

	testInvalidatedEnrollment := func(t *testing.T, invalidate func(store.AppleReminderBootstrap, [32]byte)) {
		challenge, late := enrollment(t)
		lateCore, err := newAppAttestVerifier(late.root, appAttestFixtureID, true)
		if err != nil {
			t.Fatal(err)
		}
		actualVerifier, err := newAppleReminderVerifier(settings, lateCore, []AppleReminderBuild{build}, func() time.Time { return late.now })
		if err != nil {
			t.Fatal(err)
		}
		slowVerifier := func(ctx context.Context, input store.AppleReminderVerification) (store.AppleReminderDevice, error) {
			invalidate(challenge, late.keyID)
			return actualVerifier(ctx, input)
		}
		evidence := append(append([]byte(nil), late.keyID[:]...), late.attestation...)
		_, err = settings.ExchangeAppleReminder(ctx, slowVerifier, actor, family.FamilyID, lane, "enroll",
			store.AppleReminderExchangeInput{Bootstrap: challenge.Bootstrap, Attestation: base64.StdEncoding.EncodeToString(evidence),
				AppleReminderActionInput: store.AppleReminderActionInput{EnrollmentKey: hex.EncodeToString(late.keyID[:])}})
		if !errors.Is(err, store.ErrReminderPermission) {
			t.Error("invalidated enrollment committed", err)
		}
		scope := store.AppleReminderKeyScope{Actor: actor, Family: family.FamilyID, Lane: lane,
			AppIDHash: lateCore.appIDHash, Production: true}
		if _, err := settings.LoadAppleReminderKey(ctx, scope, late.keyID); !errors.Is(err, store.ErrReminderPermission) {
			t.Error("invalidated request left a durable device key", err)
		}
	}
	t.Run("slow enrollment cannot write after challenge expires", func(t *testing.T) {
		testInvalidatedEnrollment(t, func(challenge store.AppleReminderBootstrap, _ [32]byte) {
			serviceTime = time.Unix(challenge.ExpiresAt, 0).Add(time.Second)
		})
	})
	serviceTime = at
	t.Run("slow enrollment cannot write after another challenge supersedes its claim", func(t *testing.T) {
		testInvalidatedEnrollment(t, func(_ store.AppleReminderBootstrap, _ [32]byte) { enrollment(t) })
	})
	t.Run("uncommitted recovery retires the exact claim even if the clock rolls back", func(t *testing.T) {
		testInvalidatedEnrollment(t, func(challenge store.AppleReminderBootstrap, key [32]byte) {
			serviceTime = time.Unix(challenge.ExpiresAt, 0).Add(time.Second)
			found, err := settings.RecoverAppleReminderEnrollment(ctx, actor, family.FamilyID, lane, recovery(challenge, key))
			if err != nil || found {
				t.Fatal("abandoned enrollment did not return authoritative absence", err)
			}
			serviceTime = at
		})
	})
	t.Run("request lost before native enrollment reaches the server", func(t *testing.T) {
		challenge, unused := enrollment(t)
		found, err := settings.RecoverAppleReminderEnrollment(ctx, actor, family.FamilyID, lane, recovery(challenge, unused.keyID))
		if err != nil || found {
			t.Fatal("unsent enrollment did not return authoritative absence", err)
		}
		if err := s.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM reminder_apple_bootstraps WHERE id=?)", challenge.Bootstrap).Scan(&found); err != nil || found {
			t.Fatal("unsent challenge was still live after recovery", err)
		}
	})
	t.Run("sign in again can recover only after the previous family closes", func(t *testing.T) {
		challenge, unused := enrollment(t)
		newGuest, err := m.NativeStart(ctx, "ios")
		if err != nil {
			t.Fatal(err)
		}
		newInstall, err := m.NativeLoad(ctx, newGuest.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		_, newAnchor, err := m.LoginSession(ctx, owner.Email, "synthetic pantry account password", newGuest.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		newSession, err := m.NativeBind(ctx, newAnchor, "ios", newInstall.FamilyID)
		if err != nil {
			t.Fatal(err)
		}
		current, err := m.NativeLoad(ctx, newSession.AccessToken)
		if err != nil || current.FamilyID == family.FamilyID {
			t.Fatal("fixture did not create an independent current family", err)
		}
		currentActor := store.PersonalActor{Native: true, UserID: owner.ID, SessionHash: Hash(newSession.AccessToken)}
		if _, err := settings.RecoverAppleReminderEnrollment(ctx, currentActor, current.FamilyID, lane, recovery(challenge, unused.keyID)); !errors.Is(err, store.ErrReminderPermission) {
			t.Fatal("a different live family could close a pending enrollment", err)
		}
		if err := s.DB.Exec("DELETE FROM native_families WHERE id=?", family.FamilyID).Error; err != nil {
			t.Fatal(err)
		}
		if found, err := settings.RecoverAppleReminderEnrollment(ctx, currentActor, current.FamilyID, lane, recovery(challenge, unused.keyID)); err != nil || found {
			t.Fatal("same-account replacement could not retire an uncommitted attempt", err)
		}
		if found, err := settings.RecoverAppleReminderEnrollment(ctx, currentActor, current.FamilyID, lane, recovery(enroll, f.keyID)); err != nil || !found {
			t.Fatal("same-account replacement lost the committed device key", err)
		}
	})
}
