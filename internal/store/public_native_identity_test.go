package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestPublicNativePolicyFencesNewPlannerSubmissionDuringWithdrawal(t *testing.T) {
	db, _, _ := plannerPermissionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	policy, err := db.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	request, stop := context.WithCancel(ctx)
	defer stop()
	release, admitted := db.BeginPublicProviderSubmission(stop)
	if !admitted {
		t.Fatal("current submission was not admitted")
	}
	releaseOnce := sync.OnceFunc(release)
	defer releaseOnce()
	if _, err := db.SetPublicNativeIdentityPolicy(ctx, policy.Revision-1, false, 0, time.Now()); err == nil || request.Err() != nil {
		t.Fatal("stale policy command affected a current provider submission")
	}
	result := make(chan error, 1)
	go func() {
		_, err := db.SetPublicNativeIdentityPolicy(ctx, policy.Revision, false, 0, time.Now())
		result <- err
	}()
	select {
	case <-request.Done():
	case <-ctx.Done():
		t.Fatal("withdrawal did not cancel the active provider submission")
	}
	if db.publicProvider.policyWrite.TryLock() {
		db.publicProvider.policyWrite.Unlock()
		t.Error("another policy transition could read a stale revision during withdrawal")
	}
	if finish, ok := db.BeginPublicProviderSubmission(stop); ok {
		finish()
		t.Error("withdrawal admitted another provider submission")
	}
	select {
	case err := <-result:
		t.Fatalf("withdrawal returned before the cancelled connection finished: %v", err)
	default:
	}
	releaseOnce()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("withdrawal did not commit following connection teardown")
	}
}

func TestPublicNativeIdentityUpgradePreservesPrivateFamiliesAndDependencies(t *testing.T) {
	ctx := t.Context()
	s := nativeIdentityPriorStore(t)
	for _, step := range []func(context.Context) error{
		s.migrateNativeIdentity, s.migrateNativeIdentityPolicy, s.migrateNotificationIdentity, s.migratePlannerPermissions,
	} {
		if err := step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	const preview = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const pilot = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	minimisationSQL(t, s, "UPDATE native_identity_policy SET revision=7,active=1 WHERE id=1")
	minimisationSQL(t, s, `INSERT INTO sessions(hash,user_id,expires_unix)
SELECT 'pilot-anchor',user_id,9999999998 FROM sessions WHERE hash='retained-session'`)
	minimisationSQL(t, s, `INSERT INTO native_families
(id,anchor_hash,platform,expires_unix,identity_lane,identity_revision)
VALUES(?,'pilot-anchor','android',9999999998,'app',7)`, pilot)
	var inc string
	if err := s.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=(SELECT user_id FROM sessions WHERE hash='retained-session')").Scan(&inc); err != nil {
		t.Fatal(err)
	}
	minimisationSQL(t, s, "INSERT INTO reminder_preferences VALUES(?, 'Europe/Brussels',1,0,0,0,1,0)", inc)
	occ := strings.Repeat("c", 32)
	minimisationSQL(t, s, "INSERT INTO reminder_occurrences VALUES(?,?,'current','2026-12-14',100,200,1,1,0)", occ, inc)
	for _, lane := range []struct {
		id, access, platform, provider, lane, marker string
		revision                                     int
	}{
		{preview, "preview-access", "ios", "apns", "preview", "d", 0},
		{pilot, "pilot-access", "android", "fcm", "app", "e", 7},
	} {
		minimisationSQL(t, s, `INSERT INTO sessions(hash,user_id,expires_unix)
SELECT ?,user_id,9999999997 FROM sessions WHERE hash='retained-session'`, lane.access)
		minimisationSQL(t, s, "INSERT INTO native_accesses VALUES(?,?)", lane.access, lane.id)
		minimisationSQL(t, s, "INSERT INTO native_refreshes VALUES(?,?,NULL),(?,?,777)",
			strings.Repeat(lane.marker, 64), lane.id, strings.Repeat(lane.marker, 63)+"0", lane.id)
		minimisationSQL(t, s, `INSERT INTO reminder_installations
(family_id,incarnation,platform,provider,token_tag,token_cipher,refreshed_unix,identity_lane,environment,identity_revision)
VALUES(?,?,?,?,randomblob(32),randomblob(100),100,?,'production',?)`,
			lane.id, inc, lane.platform, lane.provider, lane.lane, lane.revision)
		minimisationSQL(t, s, `INSERT INTO reminder_dispatches
(reference,occurrence,family_id,state,next_attempt,attempts,identity_lane,environment,identity_revision)
VALUES(?,?,?,'pending',100,1,?,'production',?)`,
			strings.Repeat(lane.marker, 32), occ, lane.id, lane.lane, lane.revision)
	}
	snapshot := func(db *Store) []string {
		t.Helper()
		var result []string
		for _, query := range []string{
			`SELECT json_group_array(json_array(hash,user_id,expires_unix)) FROM (SELECT * FROM sessions ORDER BY hash)`,
			`SELECT json_group_array(json_array(id,anchor_hash,platform,expires_unix,identity_lane,identity_revision)) FROM (SELECT * FROM native_families ORDER BY id)`,
			`SELECT json_group_array(json_array(hash,family_id)) FROM (SELECT * FROM native_accesses ORDER BY hash)`,
			`SELECT json_group_array(json_array(hash,family_id,consumed_unix)) FROM (SELECT * FROM native_refreshes ORDER BY hash)`,
			`SELECT json_group_array(json_array(family_id,incarnation,hex(token_cipher),hex(token_tag),identity_lane,identity_revision)) FROM (SELECT * FROM reminder_installations ORDER BY family_id)`,
			`SELECT json_group_array(json_array(reference,family_id,state,next_attempt,attempts,identity_lane,identity_revision)) FROM (SELECT * FROM reminder_dispatches ORDER BY reference)`,
		} {
			var value string
			if err := db.SQL.QueryRow(query).Scan(&value); err != nil {
				t.Fatal(err)
			}
			result = append(result, value)
		}
		return result
	}
	before := snapshot(s)
	minimisationSQL(t, s, "CREATE TRIGGER stop_public_migration BEFORE UPDATE ON schema_migrations WHEN NEW.version=33 BEGIN SELECT RAISE(ABORT,'public identity rollback fixture'); END")
	if err := s.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "public identity rollback fixture") {
		t.Fatalf("migration failed before intended transactional cutoff: %v", err)
	}
	var version, enabled, partial int
	if err := s.SQL.QueryRow("SELECT version FROM schema_migrations").Scan(&version); err != nil || version != 32 {
		t.Fatalf("abort did not preserve schema 32: %d %v", version, err)
	}
	if err := s.SQL.QueryRow("PRAGMA foreign_keys").Scan(&enabled); err != nil || enabled != 1 {
		t.Fatalf("abort left foreign keys disabled: %d %v", enabled, err)
	}
	if err := s.SQL.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name IN ('native_families_v33','public_native_identity_policy')").Scan(&partial); err != nil || partial != 0 {
		t.Fatalf("abort published temporary objects: %d %v", partial, err)
	}
	if !reflect.DeepEqual(before, snapshot(s)) {
		t.Fatal("aborted migration changed protected private records")
	}
	minimisationSQL(t, s, "DROP TRIGGER stop_public_migration")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshot(s)) {
		t.Fatal("migration changed native or reminder records")
	}
	if err := s.SQL.QueryRow("PRAGMA foreign_keys").Scan(&enabled); err != nil || enabled != 1 {
		t.Fatalf("migration left foreign keys disabled: %d %v", enabled, err)
	}
	p, err := s.PublicNativeIdentityPolicy(ctx)
	if err != nil || p != (NativeIdentityPolicy{}) {
		t.Fatalf("new public policy was not closed: %+v %v", p, err)
	}
	p, err = s.NativeIdentityPolicy(ctx)
	if err != nil || p.Revision != 7 || !p.Active {
		t.Fatalf("existing Pilot policy changed: %+v %v", p, err)
	}
	minimisationSQL(t, s, "DELETE FROM native_families WHERE id=?", pilot)
	var stale int
	if err := s.SQL.QueryRow(`SELECT
(SELECT count(*) FROM sessions WHERE hash IN ('pilot-anchor','pilot-access')) +
(SELECT count(*) FROM native_refreshes WHERE family_id=?) +
(SELECT count(*) FROM reminder_installations WHERE family_id=?)`, pilot, pilot).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("native family deletion stopped revoking its dependent data: %d %v", stale, err)
	}
}

func TestPublicNativeActorRequiresCurrentPersistedAuthority(t *testing.T) {
	s := shoppingStore(t)
	now := time.Now().UTC()
	ctx := t.Context()
	p, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&Session{Hash: "public-anchor", UserID: Ptr(int64(1)), ExpiresUnix: 9999999999},
		&NativeFamily{ID: strings.Repeat("c", 32), AnchorHash: "public-anchor", Platform: "ios", ExpiresUnix: 9999999999, IdentityLane: PublicNativeLane, IdentityRevision: p.Revision},
		&Session{Hash: "public-access", UserID: Ptr(int64(1)), ExpiresUnix: 9999999999},
		&NativeAccess{Hash: "public-access", FamilyID: strings.Repeat("c", 32)},
	} {
		if err := s.DB.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	actor := PersonalActor{UserID: 1, SessionHash: "public-access", Native: true}
	check := func(ctx context.Context, want error) {
		t.Helper()
		err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return nativeActorAuthority(tx, 1, actor) })
		if !errors.Is(err, want) {
			t.Fatalf("mutation authority: %v, want %v", err, want)
		}
	}
	check(ctx, ErrAccountAccess)
	check(WithNativeIdentityAuthority(ctx, p.Revision), ErrAccountAccess)
	bound := WithPublicNativeIdentityAuthority(ctx, p.Revision, 0)
	check(bound, nil)
	until := now.Add(time.Minute).Unix()
	if _, err := s.SetPublicNativeIdentityPolicy(ctx, p.Revision, false, until, now); err != nil {
		t.Fatal(err)
	}
	check(bound, ErrAccountAccess)
	check(WithPublicNativeIdentityAuthority(ctx, p.Revision, until+1), ErrAccountAccess)
	grace := WithPublicNativeIdentityAuthority(ctx, p.Revision, until)
	check(grace, nil)
	minimisationSQL(t, s, "UPDATE public_native_identity_policy SET sync_until=unixepoch()-1 WHERE id=1")
	check(grace, ErrAccountAccess)
}

func TestPublicNativePolicyRestoreKeepsOrdinaryAdmissionClosed(t *testing.T) {
	for _, grace := range []bool{false, true} {
		name := "active snapshot"
		if grace {
			name = "snapshot with sync grace"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := shoppingStore(t)
			journalPath := s.Path + ".lifecycle"
			journal, err := s.InitializeLifecycleJournal(ctx, journalPath)
			if err != nil {
				t.Fatal(err)
			}
			if err = journal.Close(); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			p, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, now)
			if err != nil {
				t.Fatal(err)
			}
			if grace {
				p, err = s.SetPublicNativeIdentityPolicy(ctx, p.Revision, false, now.Add(time.Hour).Unix(), now)
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			snapshot := filepath.Join(dir, "before-withdrawal.sqlite")
			if err = s.Backup(ctx, snapshot); err != nil {
				t.Fatal(err)
			}
			withdrawn, err := s.SetPublicNativeIdentityPolicy(ctx, p.Revision, false, 0, now)
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dir, "restored.sqlite")
			if err = Restore(ctx, snapshot, target, AccountRestoreOptions{JournalPath: journalPath}); err != nil {
				t.Fatal(err)
			}
			copy, err := Open(target, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = copy.Close() }()
			got, err := copy.PublicNativeIdentityPolicy(ctx)
			if err != nil || got != withdrawn {
				t.Fatalf("restore reintroduced older public authority: %+v instead of %+v (%v)", got, withdrawn, err)
			}
			if err := copy.Validate(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
