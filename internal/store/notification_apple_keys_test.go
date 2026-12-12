package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"
)

func TestAppleReminderKeyCounterSurvivesReopenAndRejectsOtherScopes(t *testing.T) {
	ctx := t.Context()
	s, service, actors, _ := reminderDispatchFixture(t, 3)
	const pilot = "00000000000000000000000000000001"
	const release = "00000000000000000000000000000002"
	const other = "00000000000000000000000000000003"
	at := service.now()
	if _, err := s.SetNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
		t.Fatal(err)
	}
	public := WithPublicNativeIdentityAuthority(ctx, 1, 0)
	minimisationSQL(t, s, "DELETE FROM reminder_installations WHERE family_id IN (?,?)", pilot, release)
	minimisationSQL(t, s, "UPDATE native_families SET identity_lane='app',identity_revision=1,platform='ios' WHERE id IN (?,?)", pilot, other)
	minimisationSQL(t, s, "UPDATE native_families SET identity_lane='public-app',identity_revision=1,platform='ios' WHERE id=?", release)
	minimisationSQL(t, s, "UPDATE sessions SET user_id=2 WHERE hash IN (?,?)", "dispatch-anchor-2", actors[2].SessionHash)
	actors[2].UserID = 2
	for i := range actors {
		oldHash := actors[i].SessionHash
		digest := sha256.Sum256([]byte(oldHash))
		actors[i].SessionHash = hex.EncodeToString(digest[:])
		minimisationSQL(t, s, "INSERT INTO sessions(hash,user_id,expires_unix) SELECT ?,user_id,expires_unix FROM sessions WHERE hash=?",
			actors[i].SessionHash, oldHash)
		minimisationSQL(t, s, "INSERT INTO native_accesses(hash,family_id) SELECT ?,family_id FROM native_accesses WHERE hash=?",
			actors[i].SessionHash, oldHash)
	}
	configure := func(settings *ReminderSettings) {
		t.Helper()
		for _, lane := range []string{"app", PublicNativeLane} {
			if err := settings.SetIdentityProviderRoute(lane, "production", func(provider string) bool { return provider == "apns" }); err != nil {
				t.Fatal(err)
			}
		}
	}
	configure(service)
	for _, bound := range []struct {
		index  int
		public bool
	}{{1, true}, {2, false}} {
		scope := ctx
		if bound.public {
			scope = public
		}
		if _, err := service.SetPreferences(scope, actors[bound.index], ReminderPreferences{Zone: "Europe/Brussels", Current: true}); err != nil {
			t.Fatal(err)
		}
	}
	appID := sha256.Sum256([]byte("disposable app identifier"))
	keyID := sha256.Sum256([]byte("disposable attested key id"))
	keyDER := []byte{1, 2, 3}
	from := AppleReminderKeyScope{Actor: actors[0], Family: pilot, Lane: "app", AppIDHash: appID, Production: true}
	to := AppleReminderKeyScope{Actor: actors[1], Family: release, Lane: PublicNativeLane, AppIDHash: appID, Production: true}
	register := func(scope AppleReminderKeyScope, contents []byte) error {
		t.Helper()
		fields := AppleReminderActionInput{EnrollmentKey: hex.EncodeToString(keyID[:])}
		start, err := service.IssueAppleReminderBootstrap(ctx, scope.Actor, scope.Family, scope.Lane,
			AppleReminderBootstrapInput{Operation: "enroll", AppleReminderActionInput: fields})
		if err != nil {
			t.Fatal(err)
		}
		digest, _, err := appleReminderRequestBinding(scope.Actor, scope.Family, scope.Lane, "enroll", fields)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := service.consumeAppleReminderBootstrap(ctx, scope.Actor, scope.Family, scope.Lane, "enroll", start.Bootstrap, digest)
		if err != nil {
			t.Fatal(err)
		}
		return service.RegisterAppleReminderKey(ctx, scope, keyID, contents, proof.enrollment)
	}
	if err := register(from, keyDER); err != nil {
		t.Fatal(err)
	}
	crossAccount := AppleReminderKeyScope{Actor: actors[2], Family: other, Lane: "app", AppIDHash: appID, Production: true}
	envChange := from
	envChange.Production = false
	appChange := from
	appChange.AppIDHash[0] ^= 128
	for _, wrong := range []AppleReminderKeyScope{crossAccount, envChange, appChange} {
		if _, err := service.LoadAppleReminderKey(ctx, wrong, keyID); !errors.Is(err, ErrReminderPermission) {
			t.Fatal("foreign key scope read enrollment", err)
		}
		if err := register(wrong, keyDER); !errors.Is(err, ErrReminderPermission) {
			t.Fatal("foreign key scope reused enrollment", err)
		}
	}
	if err := register(from, []byte{1, 2, 4}); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("existing enrollment changed public key", err)
	}
	initial, err := service.LoadAppleReminderKey(public, to, keyID)
	if err != nil || initial.Counter != 0 {
		t.Fatal("same-device public session could not load its existing key", err)
	}
	start := make(chan struct{})
	done := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			done <- service.AdvanceAppleReminderCounter(public, to, keyID, initial.Counter, 1)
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
		t.Fatalf("concurrent assertions committed %d times", succeeded)
	}
	if err := register(from, keyDER); err != nil {
		t.Fatal("identical registration retry failed", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(s.Path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	service, err = NewReminderSettings(reopened, service.key, service.read, service.now)
	if err != nil {
		t.Fatal(err)
	}
	configure(service)
	stored, err := service.LoadAppleReminderKey(public, to, keyID)
	if err != nil || stored.Counter != 1 {
		t.Fatal("reopen or enrollment retry reset the counter", err)
	}
	if err := service.AdvanceAppleReminderCounter(public, to, keyID, 0, 1); !errors.Is(err, ErrReminderPermission) {
		t.Fatal("stale counter accepted after reopening", err)
	}
	if err := service.AdvanceAppleReminderCounter(public, to, keyID, 1, 2); err != nil {
		t.Fatal("new counter failed after reopening", err)
	}

	journal, err := reopened.InitializeLifecycleJournal(ctx, reopened.Path+".lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = journal.Close() }()
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := reopened.Backup(ctx, backup); err != nil {
		t.Fatal(err)
	}
	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	if err := Restore(ctx, backup, restoredPath, AccountRestoreOptions{JournalPath: journal.Path}); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(restoredPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	var rows int
	if err := restored.SQL.QueryRow("SELECT count(*) FROM reminder_apple_attest_keys").Scan(&rows); err != nil || rows != 0 {
		t.Fatal("restore resurrected App Attest key or counter state", rows, err)
	}
	if err := reopened.SQL.QueryRow("SELECT count(*) FROM reminder_apple_attest_keys WHERE counter=2").Scan(&rows); err != nil || rows != 1 {
		t.Fatal("restore mutated the live source counter", rows, err)
	}
	minimisationSQL(t, reopened, "DELETE FROM users WHERE user_id=1")
	if err := reopened.SQL.QueryRow("SELECT count(*) FROM reminder_apple_attest_keys").Scan(&rows); err != nil || rows != 0 {
		t.Fatal("account deletion retained the App Attest key", rows, err)
	}
}
