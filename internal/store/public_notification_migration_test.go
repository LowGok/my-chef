package store

import (
	"reflect"
	"strings"
	"testing"
)

func publicNotificationPriorStore(t *testing.T) (*Store, string, string, string) {
	t.Helper()
	ctx := t.Context()
	s := nativeIdentityPriorStore(t)
	for _, step := range []func() error{
		func() error { return s.migrateNativeIdentity(ctx) },
		func() error { return s.migrateNativeIdentityPolicy(ctx) },
		func() error { return s.migrateNotificationIdentity(ctx) },
		func() error { return s.migratePlannerPermissions(ctx) },
		func() error { return s.migratePublicNativeIdentity(ctx) },
		func() error { return s.migratePublicBrowserAuthority(ctx) },
		func() error { return s.migratePublicPlannerAuthority(ctx) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	var incarnation string
	if err := s.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=(SELECT user_id FROM sessions WHERE hash='retained-session')").Scan(&incarnation); err != nil {
		t.Fatal(err)
	}
	occurrence := strings.Repeat("c", 32)
	minimisationSQL(t, s, "INSERT INTO reminder_preferences VALUES(?, 'Europe/Brussels',1,0,0,0,1,0)", incarnation)
	minimisationSQL(t, s, "INSERT INTO reminder_occurrences VALUES(?,?,'current','2026-12-14',100,200,1,1,0)", occurrence, incarnation)
	for _, item := range []struct {
		family, anchor, lane, platform, provider, environment, state, reference string
		revision                                                                int
	}{
		{strings.Repeat("a", 32), "retained-session", "preview", "ios", "apns", "development", "pending", strings.Repeat("d", 32), 0},
		{strings.Repeat("b", 32), "push-pilot", "app", "android", "fcm", "production", "accepted", strings.Repeat("e", 32), 7},
	} {
		if item.lane == "app" {
			minimisationSQL(t, s, "INSERT INTO sessions(hash,user_id,expires_unix) SELECT ?,user_id,9999999998 FROM sessions WHERE hash='retained-session'", item.anchor)
			minimisationSQL(t, s, "INSERT INTO native_families(id,anchor_hash,platform,expires_unix,identity_lane,identity_revision) VALUES(?,?,?,9999999998,?,?)", item.family, item.anchor, item.platform, item.lane, item.revision)
		}
		minimisationSQL(t, s, `INSERT INTO reminder_installations
(family_id,incarnation,platform,provider,token_tag,token_cipher,refreshed_unix,identity_lane,environment,identity_revision)
VALUES(?,?,?,?,randomblob(32),randomblob(100),100,?,?,?)`,
			item.family, incarnation, item.platform, item.provider, item.lane, item.environment, item.revision)
		minimisationSQL(t, s, `INSERT INTO reminder_dispatches
(reference,occurrence,family_id,state,next_attempt,attempts,submission_deadline,schedule_checked,identity_lane,environment,identity_revision)
VALUES(?,?,?,?,110,1,160,103,?,?,?)`,
			item.reference, occurrence, item.family, item.state, item.lane, item.environment, item.revision)
	}
	family := strings.Repeat("f", 32)
	minimisationSQL(t, s, "INSERT INTO sessions(hash,user_id,expires_unix) SELECT 'public-push',user_id,9999999998 FROM sessions WHERE hash='retained-session'")
	minimisationSQL(t, s, "INSERT INTO native_families(id,anchor_hash,platform,expires_unix,identity_lane,identity_revision) VALUES(?,'public-push','android',9999999998,'public-app',3)", family)
	minimisationSQL(t, s, "UPDATE public_native_identity_policy SET revision=3,active=1 WHERE id=1")
	return s, incarnation, occurrence, family
}

func reminderMigrationSnapshot(t *testing.T, s *Store) []string {
	t.Helper()
	var result []string
	for _, query := range []string{
		`SELECT json_group_array(json_array(incarnation,zone,current_enabled,advance_enabled,advance_day,advance_minute,revision,next_evaluation))
FROM (SELECT * FROM reminder_preferences ORDER BY incarnation)`,
		`SELECT json_group_array(json_array(id,incarnation,purpose,target_week,scheduled,deadline,revision,frozen,next_check))
FROM (SELECT * FROM reminder_occurrences ORDER BY id)`,
		`SELECT json_group_array(json_array(family_id,incarnation,platform,provider,hex(token_cipher),hex(token_tag),refreshed_unix,identity_lane,environment,identity_revision))
FROM (SELECT * FROM reminder_installations ORDER BY family_id)`,
		`SELECT json_group_array(json_array(reference,occurrence,family_id,state,next_attempt,attempts,submission_deadline,schedule_checked,identity_lane,environment,identity_revision))
FROM (SELECT * FROM reminder_dispatches ORDER BY reference)`,
	} {
		var row string
		if err := s.SQL.QueryRow(query).Scan(&row); err != nil {
			t.Fatal(err)
		}
		result = append(result, row)
	}
	return result
}

func publicMigrationOccurrence(t *testing.T, s *Store, owner string) string {
	t.Helper()
	publicOccurrence := strings.Repeat("9", 32)
	minimisationSQL(t, s, `INSERT INTO reminder_preferences
(incarnation, public_app, zone, current_enabled, advance_enabled, advance_day, advance_minute, revision, next_evaluation)
VALUES(?,1,'Europe/Brussels',1,0,0,0,1,0)`, owner)
	minimisationSQL(t, s, `INSERT INTO reminder_occurrences
(id,incarnation,public_app,purpose,target_week,scheduled,deadline,revision,frozen,next_check)
VALUES(?,?,1,'current','2026-12-14',100,200,1,0,0)`, publicOccurrence, owner)
	return publicOccurrence
}

func TestPublicNotificationMigrationPreservesPrivateRowsAndRejectsCrossLaneWork(t *testing.T) {
	s, owner, occurrence, family := publicNotificationPriorStore(t)
	before := reminderMigrationSnapshot(t, s)
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, reminderMigrationSnapshot(t, s)) {
		t.Fatal("notification migration changed protected private records")
	}
	insert := `INSERT INTO reminder_installations
(family_id,incarnation,platform,provider,token_tag,token_cipher,refreshed_unix,identity_lane,environment,identity_revision)
VALUES(?,?,'android','fcm',randomblob(32),randomblob(100),100,?,?,?)`
	for _, row := range []struct {
		lane, environment string
		revision          int
	}{
		{"app", "production", 3}, {"public-app", "development", 3}, {"public-app", "production", 1},
	} {
		if _, err := s.SQL.Exec(insert, family, owner, row.lane, row.environment, row.revision); err == nil {
			t.Fatalf("accepted misrouted public registration %+v", row)
		}
	}
	if _, err := s.SQL.Exec(insert, family, owner, "public-app", "production", 3); err != nil {
		t.Fatalf("migration did not admit its exact public registration: %v", err)
	}
	insertDispatch := `INSERT INTO reminder_dispatches
(reference,occurrence,family_id,state,next_attempt,attempts,identity_lane,environment,identity_revision)
VALUES(?,?,?,'pending',100,1,'public-app','production',?)`
	publicOccurrence := publicMigrationOccurrence(t, s, owner)
	if _, err := s.SQL.Exec(insertDispatch, strings.Repeat("7", 32), publicOccurrence, family, 1); err == nil {
		t.Fatal("a stale public dispatch was admitted")
	}
	if _, err := s.SQL.Exec(insertDispatch, strings.Repeat("7", 32), occurrence, family, 3); err == nil {
		t.Fatal("public dispatch accepted a private occurrence")
	}
	if _, err := s.SQL.Exec("UPDATE reminder_dispatches SET occurrence=? WHERE reference=?", publicOccurrence, strings.Repeat("d", 32)); err == nil {
		t.Fatal("Preview dispatch accepted a public occurrence on update")
	}
	minimisationSQL(t, s, insertDispatch, strings.Repeat("7", 32), publicOccurrence, family, 3)
	if _, err := s.SQL.Exec("UPDATE reminder_dispatches SET identity_lane='app' WHERE reference=?", strings.Repeat("7", 32)); err == nil {
		t.Fatal("public dispatch could be retargeted to Pilot")
	}
	minimisationSQL(t, s, "DELETE FROM native_families WHERE id=?", family)
	var n int
	if err := s.SQL.QueryRow("SELECT count(*) FROM reminder_installations WHERE family_id=?", family).Scan(&n); err != nil || n != 0 {
		t.Fatal("installation was not deleted when its family retired", n, err)
	}
}

func TestPublicNotificationMigrationLeavesSchema35OnCommitFailure(t *testing.T) {
	s, _, _, _ := publicNotificationPriorStore(t)
	before := reminderMigrationSnapshot(t, s)
	minimisationSQL(t, s, "CREATE TRIGGER reject_notification_transition BEFORE UPDATE ON schema_migrations WHEN NEW.version=36 BEGIN SELECT RAISE(ABORT,'public notification rollback fixture'); END")
	if err := s.Migrate(t.Context()); err == nil || !strings.Contains(err.Error(), "public notification rollback fixture") {
		t.Fatalf("migration failed before its intended transactional cutoff: %v", err)
	}
	var version int
	if err := s.SQL.QueryRow("SELECT version FROM schema_migrations").Scan(&version); err != nil || version != 35 {
		t.Fatal("interrupted migration did not preserve schema 35", version, err)
	}
	if !reflect.DeepEqual(before, reminderMigrationSnapshot(t, s)) {
		t.Fatal("interrupted migration changed protected private records")
	}
}

func TestPublicNotificationMigrationRejectsMislabelledFamilyAndRetargeting(t *testing.T) {
	s, owner, occurrence, family := publicNotificationPriorStore(t)
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	reference := strings.Repeat("7", 32)
	insert := `INSERT INTO reminder_dispatches
(reference,occurrence,family_id,state,next_attempt,attempts,identity_lane,environment,identity_revision)
VALUES(?,?,?,'pending',100,1,?,'production',?)`
	for _, lane := range []string{"preview", "app"} {
		if _, err := s.SQL.Exec(insert, reference, occurrence, family, lane, 0); err == nil {
			t.Fatalf("public family could occupy its dispatch slot as %s", lane)
		}
	}
	minimisationSQL(t, s, `INSERT INTO reminder_installations
(family_id,incarnation,platform,provider,token_tag,token_cipher,refreshed_unix,identity_lane,environment,identity_revision)
VALUES(?,?,'android','fcm',randomblob(32),randomblob(100),100,'public-app','production',3)`, family, owner)
	minimisationSQL(t, s, insert, reference, publicMigrationOccurrence(t, s, owner), family, "public-app", 3)
	if _, err := s.SQL.Exec("UPDATE reminder_installations SET platform='ios',provider='apns' WHERE family_id=?", family); err == nil {
		t.Fatal("public registration could switch providers")
	}
	if _, err := s.SQL.Exec("UPDATE reminder_dispatches SET family_id=? WHERE reference=?", strings.Repeat("9", 32), reference); err == nil {
		t.Fatal("public dispatch could switch families")
	}
}
