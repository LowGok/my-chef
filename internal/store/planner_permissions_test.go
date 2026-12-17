package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/domain"
	"gorm.io/gorm"
)

func TestPlannerPermissionMigration(t *testing.T) {
	ctx := context.Background()
	db := nativeIdentityPriorStore(t)
	for _, step := range []func(context.Context) error{
		db.migrateNativeIdentity, db.migrateNativeIdentityPolicy, db.migrateNotificationIdentity,
	} {
		if err := step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	legacyOwner := User{FirstName: "Legacy", LastName: "Planner", Email: "legacy@test.invalid", Username: "legacy", Password: "hash"}
	if err := db.DB.Create(&legacyOwner).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckSchema(ctx); err != nil {
		t.Fatal(err)
	}
	var preserved User
	if err := db.DB.First(&preserved, legacyOwner.ID).Error; err != nil || preserved.Email != legacyOwner.Email {
		t.Fatalf("migration changed existing account: %v", err)
	}
	var version int
	if err := db.SQL.QueryRow("SELECT version FROM schema_migrations").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != len(schemaVersions) {
		t.Fatalf("planner permission upgrade version = %d, want %d", version, len(schemaVersions))
	}
}

func TestPlannerPermissionAdmission(t *testing.T) {
	ctx := context.Background()
	db, first, second := plannerPermissionFixture(t)
	scope := PlannerPermissionScope{
		NoticeRevision: "planner-v1",
		FieldsDigest:   sha256.Sum256([]byte("fictional reviewed inputs")),
		Recipients:     "gemini",
		Stages:         PlannerStageText,
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	deadline := now.Add(time.Minute)
	prepared, err := db.PreparePlannerPermission(ctx, first, scope, time.Minute, clock)
	if err != nil || prepared.State != PlannerPermissionPrepared || !prepared.Deadline.Equal(deadline) {
		t.Fatalf("prepare = %+v, %v", prepared, err)
	}

	now = now.Add(30 * time.Second)
	prepared, err = db.PreparePlannerPermission(ctx, first, scope, time.Minute, clock)
	if err != nil || !prepared.Deadline.Equal(deadline) {
		t.Fatalf("replayed prepare changed deadline = %+v, %v", prepared, err)
	}
	for name, changed := range map[string]PlannerPermissionScope{
		"notice":    {NoticeRevision: "planner-v2", FieldsDigest: scope.FieldsDigest, Recipients: scope.Recipients, Stages: scope.Stages},
		"fields":    {NoticeRevision: scope.NoticeRevision, FieldsDigest: sha256.Sum256([]byte("changed inputs")), Recipients: scope.Recipients, Stages: scope.Stages},
		"stages":    {NoticeRevision: scope.NoticeRevision, FieldsDigest: scope.FieldsDigest, Recipients: "gemini,cloudinary", Stages: PlannerStageText | PlannerStageImage | PlannerStageUpload},
		"recipient": {NoticeRevision: scope.NoticeRevision, FieldsDigest: scope.FieldsDigest, Recipients: "different-gemini", Stages: scope.Stages},
	} {
		if _, err := db.AdmitPlannerPermission(ctx, first, changed, clock); !errors.Is(err, ErrPlannerPermission) {
			t.Fatalf("changed %s admission = %v", name, err)
		}
	}
	wrongLane := first
	wrongLane.Lane = "preview"
	for _, wrong := range []PlannerPermissionKey{wrongLane, second} {
		if _, err := db.AdmitPlannerPermission(ctx, wrong, scope, clock); !errors.Is(err, ErrPlannerPermission) {
			t.Fatalf("different scope admitted = %v", err)
		}
		if _, err := db.PlannerPermissionStatus(ctx, wrong, clock); !errors.Is(err, ErrPlannerPermission) {
			t.Fatalf("different scope status = %v", err)
		}
	}
	now = deadline.Add(-time.Nanosecond)
	if _, err := db.AdmitPlannerPermission(ctx, first, scope, clock); err != nil {
		t.Fatal(err)
	}
	status, err := db.PlannerPermissionStatus(ctx, first, clock)
	if err != nil || status.State != PlannerPermissionAdmitted || !status.Deadline.Equal(deadline) {
		t.Fatalf("recover lost admission = %+v, %v", status, err)
	}
	if _, err := db.AdmitPlannerPermission(ctx, first, scope, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("duplicate admission = %v", err)
	}
	status, err = db.CancelPlannerPermission(ctx, first, clock)
	if err != nil || status.State != PlannerPermissionCancelled {
		t.Fatalf("cancel admitted = %+v, %v", status, err)
	}
	if _, err := db.AdmitPlannerPermission(ctx, first, scope, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("cancelled admission = %v", err)
	}

	unknown := first
	unknown.Handle = strings.Repeat("b", 32)
	if _, err := db.PlannerPermissionStatus(ctx, unknown, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("unknown request status = %v", err)
	}
	status, err = db.CancelPlannerPermission(ctx, unknown, clock)
	if err != nil || status.State != PlannerPermissionCancelled {
		t.Fatalf("cancel before prepare = %+v, %v", status, err)
	}
	if _, err := db.PreparePlannerPermission(ctx, unknown, scope, time.Minute, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("delayed prepare after cancel = %v", err)
	}

	for _, late := range []time.Duration{0, time.Nanosecond} {
		key := first
		key.Handle = strings.Repeat("c", 31) + string(rune('0'+late.Nanoseconds()))
		prepared, err := db.PreparePlannerPermission(ctx, key, scope, time.Minute, clock)
		if err != nil {
			t.Fatal(err)
		}
		now = prepared.Deadline.Add(late)
		if _, err := db.AdmitPlannerPermission(ctx, key, scope, clock); !errors.Is(err, ErrPlannerPermission) {
			t.Fatalf("expired request admitted at %v: %v", late, err)
		}
		status, err := db.PlannerPermissionStatus(ctx, key, clock)
		if err != nil || status.State != PlannerPermissionExpired {
			t.Fatalf("expired status at %v = %+v, %v", late, status, err)
		}
	}
}

func plannerPermissionFixture(t *testing.T) (*Store, PlannerPermissionKey, PlannerPermissionKey) {
	t.Helper()
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "planner.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	makeKey := func(name string) PlannerPermissionKey {
		user := User{FirstName: "Test", LastName: "Planner", Email: name + "@test.invalid", Username: name, Password: "hash"}
		if err := db.DB.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
		key := PlannerPermissionKey{Owner: user.ID, Lane: "app", Handle: strings.Repeat("a", 32)}
		if err := db.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id = ?", user.ID).Scan(&key.Incarnation); err != nil {
			t.Fatal(err)
		}
		return key
	}
	return db, makeKey("planner-one"), makeKey("planner-two")
}

func TestPlannerPermissionRestartAndReusedAccount(t *testing.T) {
	ctx := context.Background()
	db, key, _ := plannerPermissionFixture(t)
	scope := PlannerPermissionScope{
		NoticeRevision: "planner-v1",
		FieldsDigest:   sha256.Sum256([]byte("fictional reviewed inputs")),
		Recipients:     "gemini",
		Stages:         PlannerStageText,
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	if _, err := db.PreparePlannerPermission(ctx, key, scope, time.Minute, clock); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CancelPlannerPermission(ctx, key, clock); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(db.Path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if _, err := reopened.AdmitPlannerPermission(ctx, key, scope, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("cancel reopened after process exit: %v", err)
	}
	if err := reopened.DB.Exec("DELETE FROM users WHERE user_id = ?", key.Owner).Error; err != nil {
		t.Fatal(err)
	}
	var count int
	if err := reopened.SQL.QueryRow("SELECT count(*) FROM planner_permissions").Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphaned planner permissions: %d, %v", count, err)
	}
	replacement := User{ID: key.Owner, FirstName: "New", LastName: "Planner", Email: "new@test.invalid", Username: "new-planner", Password: "hash"}
	if err := reopened.DB.Create(&replacement).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.PreparePlannerPermission(ctx, key, scope, time.Minute, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("old incarnation after account replacement: %v", err)
	}
}

func TestPlannerPermissionFinalMenuPublicationDeadline(t *testing.T) {
	ctx := context.Background()
	db, key, _ := plannerPermissionFixture(t)
	scope := PlannerPermissionScope{
		NoticeRevision: "planner-v1", FieldsDigest: sha256.Sum256([]byte("fictional reviewed inputs")),
		Recipients: "gemini", Stages: PlannerStageText,
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	input := domain.MenuInput{Dates: []string{"2026-12-10"}, Adults: 2, MaxMinutes: 30, Budget: "low", Region: "Belgium", ReplaceExisting: true}
	makeOp := func(handle string) Generation {
		t.Helper()
		op := Generation{UserID: key.Owner, Key: handle, RequestHash: handle, RequestJSON: "{}", Status: "running", Stage: "saving"}
		if err := db.DB.Create(&op).Error; err != nil {
			t.Fatal(err)
		}
		return op
	}
	originalOp := makeOp("original-fixture")
	original, err := db.SaveMenu(ctx, key.Owner, originalOp.ID, input, []domain.RecipeContent{shoppingRecipe("carrot", "100")})
	if err != nil {
		t.Fatal(err)
	}
	week := input.WeekStarts()[0]
	shopping, err := db.Shopping(ctx, key.Owner, week)
	if err != nil {
		t.Fatal(err)
	}
	for i, finalOffset := range []time.Duration{0, time.Nanosecond, -time.Nanosecond} {
		key.Handle = strings.Repeat(string(rune('d'+i)), 32)
		permission, err := db.PreparePlannerPermission(ctx, key, scope, time.Minute, clock)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.AdmitPlannerPermission(ctx, key, scope, clock); err != nil {
			t.Fatal(err)
		}
		op := makeOp(key.Handle)
		now = permission.Deadline.Add(-time.Nanosecond)
		_, err = db.SavePermittedMenu(ctx, key.Owner, op.ID, input, []domain.RecipeContent{shoppingRecipe("onion", "55")}, func(tx *gorm.DB) error {
			var staged Meal
			if err := tx.Where("creator_id=? AND creationdate=?", key.Owner, input.Dates[0]).Take(&staged).Error; err != nil {
				t.Fatal(err)
			}
			if staged.RecipeTitle != "onion" {
				t.Fatalf("publication check preceded replacement: %s", staged.RecipeTitle)
			}
			now = permission.Deadline.Add(finalOffset)
			return CheckPlannerPublication(tx, key, permission.Deadline, clock)
		})
		if finalOffset < 0 {
			if err != nil {
				t.Fatalf("final decision just before expiry: %v", err)
			}
			continue
		}
		if !errors.Is(err, ErrPlannerPermission) {
			t.Fatalf("final decision at %v: %v", finalOffset, err)
		}
		var unchanged Meal
		if err := db.DB.Where("creator_id=? AND creationdate=?", key.Owner, input.Dates[0]).Take(&unchanged).Error; err != nil ||
			unchanged.Recipe().ID != original.Recipes[0].ID {
			t.Fatalf("expired replacement lost the previous meal: %+v %v", unchanged, err)
		}
		got, err := db.Shopping(ctx, key.Owner, week)
		if err != nil || !reflect.DeepEqual(got, shopping) {
			t.Fatalf("expired replacement changed Shopping: %+v %v", got, err)
		}
		if err := db.DB.Model(&op).Update("status", "failed").Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlannerPermissionFinalImagePublicationDeadline(t *testing.T) {
	ctx := context.Background()
	db, key, _ := plannerPermissionFixture(t)
	scope := PlannerPermissionScope{
		NoticeRevision: "planner-v1", FieldsDigest: sha256.Sum256([]byte("fictional reviewed inputs")),
		Recipients: "gemini,cloudinary", Stages: PlannerStageText | PlannerStageImage | PlannerStageUpload,
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	meal := Meal{CreatorID: key.Owner, CreationDate: "2026-12-10", RecipeTitle: "Saved meal", ImageStatus: "pending",
		ImageURL: Ptr("https://fixture.invalid/original"), CloudinaryID: Ptr("original")}
	if err := db.DB.Create(&meal).Error; err != nil {
		t.Fatal(err)
	}
	for i, finalOffset := range []time.Duration{0, time.Nanosecond, -time.Nanosecond} {
		key.Handle = strings.Repeat(string(rune('d'+i)), 32)
		permission, err := db.PreparePlannerPermission(ctx, key, scope, time.Minute, clock)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.AdmitPlannerPermission(ctx, key, scope, clock); err != nil {
			t.Fatal(err)
		}
		now = permission.Deadline.Add(-time.Nanosecond)
		err = db.SavePermittedPlannerImage(ctx, key.Owner, meal.ID, "replacement", "https://fixture.invalid/replacement", func(tx *gorm.DB) error {
			var staged Meal
			if err := tx.First(&staged, meal.ID).Error; err != nil {
				t.Fatal(err)
			}
			if staged.ImageStatus != "ready" || staged.CloudinaryID == nil || *staged.CloudinaryID != "replacement" {
				t.Fatal("publication check preceded the provisional attachment")
			}
			now = permission.Deadline.Add(finalOffset)
			return CheckPlannerPublication(tx, key, permission.Deadline, clock)
		})
		if finalOffset < 0 {
			if err != nil {
				t.Fatalf("image final decision before expiry: %v", err)
			}
			continue
		}
		if !errors.Is(err, ErrPlannerPermission) {
			t.Fatalf("image final decision at %v: %v", finalOffset, err)
		}
		var unchanged Meal
		if err := db.DB.First(&unchanged, meal.ID).Error; err != nil ||
			unchanged.CloudinaryID == nil || *unchanged.CloudinaryID != "original" ||
			unchanged.ImageURL == nil || *unchanged.ImageURL != *meal.ImageURL || unchanged.ImageStatus != "pending" {
			t.Fatalf("late attachment changed prior image: %+v, %v", unchanged, err)
		}
	}
}

func TestPublicPlannerPermissionRetiresWhenPolicyChanges(t *testing.T) {
	s, private, second := plannerPermissionFixture(t)
	ctx := t.Context()
	now := time.Now()
	clock := func() time.Time { return now }
	scope := PlannerPermissionScope{
		NoticeRevision: "planner-v1", FieldsDigest: sha256.Sum256([]byte("synthetic planner inputs")),
		Recipients: "gemini", Stages: PlannerStageText,
	}
	if _, err := s.PreparePlannerPermission(ctx, private, scope, time.Minute, clock); err != nil {
		t.Fatal(err)
	}
	opened, err := s.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	public := PlannerPermissionKey{
		Owner: private.Owner, Incarnation: private.Incarnation, Lane: PublicNativeLane,
		Handle: strings.Repeat("d", 32), PublicRevision: opened.Revision,
	}
	prepared, err := s.PreparePlannerPermission(ctx, public, scope, time.Minute, clock)
	if err != nil || prepared.State != PlannerPermissionPrepared {
		t.Fatalf("current public policy could not prepare planner consent: %+v %v", prepared, err)
	}
	foreign := public
	foreign.Owner = second.Owner
	if _, err := s.PlannerPermissionStatus(ctx, foreign, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("another account read the public consent: %v", err)
	}
	if _, err := s.AdmitPlannerPermission(ctx, public, scope, clock); err != nil {
		t.Fatal(err)
	}
	checkPublication := func(key PlannerPermissionKey) error {
		return CheckPlannerPublication(s.DB.WithContext(ctx), key, prepared.Deadline, clock)
	}
	if err := checkPublication(public); err != nil {
		t.Fatal(err)
	}
	closed, err := s.SetPublicNativeIdentityPolicy(ctx, opened.Revision, false, now.Add(time.Minute).Unix(), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkPublication(public); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("Shopping sync grace authorized planner publication: %v", err)
	}
	if _, err := s.PlannerPermissionStatus(ctx, public, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("withdrawn public planner consent remained readable: %v", err)
	}
	if kept, err := s.PlannerPermissionStatus(ctx, private, clock); err != nil || kept.State != PlannerPermissionPrepared {
		t.Fatalf("public closure affected private planner state: %+v %v", kept, err)
	}
	reopened, err := s.SetPublicNativeIdentityPolicy(ctx, closed.Revision, true, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	staleHandle := public
	staleHandle.PublicRevision = reopened.Revision
	if _, err := s.PlannerPermissionStatus(ctx, staleHandle, clock); !errors.Is(err, ErrPlannerPermission) {
		t.Fatalf("reopen adopted earlier public consent: %v", err)
	}
	staleHandle.Handle = strings.Repeat("e", 32)
	if _, err := s.PreparePlannerPermission(ctx, staleHandle, scope, time.Minute, clock); err != nil {
		t.Fatal(err)
	}
}

func TestPublicPlannerMigrationPreservesPrivatePreparedAndCancelledHandles(t *testing.T) {
	ctx := t.Context()
	s := nativeIdentityPriorStore(t)
	for _, step := range []func(context.Context) error{
		s.migrateNativeIdentity, s.migrateNativeIdentityPolicy, s.migrateNotificationIdentity,
		s.migratePlannerPermissions, s.migratePublicNativeIdentity, s.migratePublicBrowserAuthority,
	} {
		if err := step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	owner := User{FirstName: "Private", LastName: "Planner", Email: "migration-planner@test.invalid", Username: "migration-planner", Password: "hash"}
	if err := s.DB.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	key := PlannerPermissionKey{Owner: owner.ID, Lane: "preview", Handle: strings.Repeat("a", 32)}
	if err := s.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=?", owner.ID).Scan(&key.Incarnation); err != nil {
		t.Fatal(err)
	}
	cancelled := key
	cancelled.Handle = strings.Repeat("b", 32)
	now := time.Now()
	deadline := now.Add(time.Minute)
	digest := sha256.Sum256([]byte("synthetic prior preferences"))
	if _, err := s.SQL.Exec(`INSERT INTO planner_permissions
(incarnation,handle,lane,notice_revision,fields_digest,recipients,stages,deadline_ns,state)
VALUES (?,?,'preview','planner-v1',?,'gemini',1,?,'prepared'),
       (?,?,'preview','',X'','',0,0,'cancelled')`,
		key.Incarnation, key.Handle, digest[:], deadline.UnixNano(), cancelled.Incarnation, cancelled.Handle); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	if status, err := s.PlannerPermissionStatus(ctx, key, clock); err != nil || status.State != PlannerPermissionPrepared || !status.Deadline.Equal(deadline) {
		t.Fatalf("schema 34 migration changed a prepared Preview handle: %+v %v", status, err)
	}
	if status, err := s.PlannerPermissionStatus(ctx, cancelled, clock); err != nil || status.State != PlannerPermissionCancelled || !status.Deadline.IsZero() {
		t.Fatalf("schema 34 migration changed a cancelled Preview handle: %+v %v", status, err)
	}
}
