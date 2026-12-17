package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/LowGok/my-chef/migrations"
	"gorm.io/gorm"
)

var ErrPlannerPermission = errors.New("planner permission unavailable")

type PlannerPermissionKey struct {
	PublicRevision int64
	Owner          int64
	Incarnation    string
	Lane           string
	Handle         string
}

type PlannerStage uint8

const (
	PlannerStageText PlannerStage = 1 << iota
	PlannerStageImage
	PlannerStageUpload
)

type PlannerPermissionScope struct {
	NoticeRevision string
	FieldsDigest   [sha256.Size]byte
	Recipients     string
	Stages         PlannerStage
}

type PlannerPermissionState string

const (
	PlannerPermissionPrepared  PlannerPermissionState = "prepared"
	PlannerPermissionAdmitted  PlannerPermissionState = "admitted"
	PlannerPermissionCancelled PlannerPermissionState = "cancelled"
	PlannerPermissionExpired   PlannerPermissionState = "expired"
)

type PlannerPermission struct {
	State    PlannerPermissionState
	Deadline time.Time
}

type plannerPermissionRow struct {
	PlannerPermission
	notice       string
	fieldsDigest []byte
	recipients   string
	stages       PlannerStage
}

func plannerPermissionSchemaChecksum() string {
	sum := sha256.Sum256([]byte(notificationIdentitySchemaChecksum() + migrations.PlannerPermissions))
	return hex.EncodeToString(sum[:])
}

func (s *Store) migratePlannerPermissions(ctx context.Context) error {
	tx, err := s.SQL.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	var checksum string
	var dirty bool
	if err := tx.QueryRowContext(ctx, "SELECT version,checksum,dirty FROM schema_migrations").Scan(&version, &checksum, &dirty); err != nil {
		return err
	}
	if version != 31 || checksum != notificationIdentitySchemaChecksum() || dirty {
		return errors.New("unexpected schema before planner permission migration")
	}
	if _, err := tx.ExecContext(ctx, migrations.PlannerPermissions); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE schema_migrations SET version=32,checksum=?,dirty=0 WHERE version=31", plannerPermissionSchemaChecksum()); err != nil {
		return err
	}
	return tx.Commit()
}

func publicPlannerAuthoritySchemaChecksum() string {
	sum := sha256.Sum256([]byte(publicBrowserAuthoritySchemaChecksum() + migrations.PublicPlannerAuthority))
	return hex.EncodeToString(sum[:])
}

func (s *Store) migratePublicPlannerAuthority(ctx context.Context) error {
	tx, err := s.SQL.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	var checksum string
	var dirty bool
	if err := tx.QueryRowContext(ctx, "SELECT version,checksum,dirty FROM schema_migrations").Scan(&version, &checksum, &dirty); err != nil {
		return err
	}
	if version != 34 || checksum != publicBrowserAuthoritySchemaChecksum() || dirty {
		return errors.New("unexpected schema before public planner authority migration")
	}
	if _, err := tx.ExecContext(ctx, migrations.PublicPlannerAuthority); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE schema_migrations SET version=35,checksum=?,dirty=0 WHERE version=34", publicPlannerAuthoritySchemaChecksum()); err != nil {
		return err
	}
	return tx.Commit()
}

func (key PlannerPermissionKey) valid() bool {
	return key.Owner > 0 && plannerHexKey(key.Incarnation) && plannerHexKey(key.Handle) &&
		((key.Lane == "app" || key.Lane == "preview") && key.PublicRevision == 0 ||
			key.Lane == PublicNativeLane && key.PublicRevision > 0)
}

func plannerHexKey(value string) bool {
	if len(value) != 32 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (scope PlannerPermissionScope) valid() bool {
	return len(scope.NoticeRevision) >= 1 && len(scope.NoticeRevision) <= 100 &&
		len(scope.Recipients) >= 1 && len(scope.Recipients) <= 200 &&
		scope.FieldsDigest != [sha256.Size]byte{} &&
		(scope.Stages == PlannerStageText || scope.Stages == PlannerStageText|PlannerStageImage|PlannerStageUpload)
}

func (row plannerPermissionRow) matches(scope PlannerPermissionScope) bool {
	return row.notice == scope.NoticeRevision && bytes.Equal(row.fieldsDigest, scope.FieldsDigest[:]) &&
		row.recipients == scope.Recipients && row.stages == scope.Stages
}

func (row plannerPermissionRow) effective(now time.Time) PlannerPermission {
	result := row.PlannerPermission
	if (result.State == PlannerPermissionPrepared || result.State == PlannerPermissionAdmitted) &&
		!now.Before(result.Deadline) {
		result.State = PlannerPermissionExpired
	}
	return result
}

// PreparePlannerPermission records only the digest of the reviewed fields. Its
// server clock and lifetime belong to the caller's trusted application path.
func (s *Store) PreparePlannerPermission(ctx context.Context, key PlannerPermissionKey, scope PlannerPermissionScope, lifetime time.Duration, clock func() time.Time) (PlannerPermission, error) {
	if !scope.valid() || lifetime <= 0 {
		return PlannerPermission{}, ErrPlannerPermission
	}
	return s.withPlannerPermission(ctx, key, clock, func(tx *sql.Tx, row plannerPermissionRow, now time.Time) (PlannerPermission, error) {
		if row.State != "" {
			status := row.effective(now)
			if status.State != PlannerPermissionPrepared || !row.matches(scope) {
				return PlannerPermission{}, ErrPlannerPermission
			}
			return status, nil
		}
		deadline := now.Add(lifetime).UTC()
		_, err := tx.ExecContext(ctx, `INSERT INTO planner_permissions
(incarnation,handle,lane,public_revision,notice_revision,fields_digest,recipients,stages,deadline_ns,state)
VALUES(?,?,?,?,?,?,?,?,?,'prepared')`, key.Incarnation, key.Handle, key.Lane, key.PublicRevision, scope.NoticeRevision,
			scope.FieldsDigest[:], scope.Recipients, scope.Stages, deadline.UnixNano())
		return PlannerPermission{State: PlannerPermissionPrepared, Deadline: deadline}, err
	})
}

// AdmitPlannerPermission consumes the prepared scope once. A caller that loses
// the response can query status, but cannot claim the operation again.
func (s *Store) AdmitPlannerPermission(ctx context.Context, key PlannerPermissionKey, scope PlannerPermissionScope, clock func() time.Time) (PlannerPermission, error) {
	if !scope.valid() {
		return PlannerPermission{}, ErrPlannerPermission
	}
	result, err := s.withPlannerPermission(ctx, key, clock, func(tx *sql.Tx, row plannerPermissionRow, now time.Time) (PlannerPermission, error) {
		if row.State != PlannerPermissionPrepared || !row.matches(scope) {
			return PlannerPermission{}, ErrPlannerPermission
		}
		status := row.effective(now)
		if status.State == PlannerPermissionPrepared {
			status.State = PlannerPermissionAdmitted
		}
		_, err := tx.ExecContext(ctx, "UPDATE planner_permissions SET state=? WHERE incarnation=? AND handle=?", status.State, key.Incarnation, key.Handle)
		return status, err
	})
	if err == nil && result.State != PlannerPermissionAdmitted {
		err = ErrPlannerPermission
	}
	return result, err
}

// AdmitPlannerPermissionIn lets the worker consume one permission in the same
// transaction that creates its operation and captures the reviewed settings.
func AdmitPlannerPermissionIn(tx *gorm.DB, key PlannerPermissionKey, scope PlannerPermissionScope, clock func() time.Time) (PlannerPermission, error) {
	if !key.valid() || !scope.valid() || clock == nil {
		return PlannerPermission{}, ErrPlannerPermission
	}
	ctx := tx.Statement.Context
	conn := tx.Statement.ConnPool
	row, err := readPlannerPermission(ctx, conn, key)
	if err != nil {
		return PlannerPermission{}, err
	}
	if !row.matches(scope) || row.effective(clock()).State != PlannerPermissionPrepared {
		return PlannerPermission{}, ErrPlannerPermission
	}
	_, err = conn.ExecContext(ctx, "UPDATE planner_permissions SET state='admitted' WHERE incarnation=? AND handle=?", key.Incarnation, key.Handle)
	return PlannerPermission{State: PlannerPermissionAdmitted, Deadline: row.Deadline}, err
}

func (s *Store) PlannerPermissionStatus(ctx context.Context, key PlannerPermissionKey, clock func() time.Time) (PlannerPermission, error) {
	return s.withPlannerPermission(ctx, key, clock, func(_ *sql.Tx, row plannerPermissionRow, now time.Time) (PlannerPermission, error) {
		if row.State == "" {
			return PlannerPermission{}, ErrPlannerPermission
		}
		return row.effective(now), nil
	})
}

// CancelPlannerPermission closes even a handle whose prepare or admission has
// not arrived. Only its original account incarnation and lane can cancel it.
func (s *Store) CancelPlannerPermission(ctx context.Context, key PlannerPermissionKey, clock func() time.Time) (PlannerPermission, error) {
	return s.withPlannerPermission(ctx, key, clock, func(tx *sql.Tx, row plannerPermissionRow, now time.Time) (PlannerPermission, error) {
		if row.State == "" {
			_, err := tx.ExecContext(ctx, `INSERT INTO planner_permissions
(incarnation,handle,lane,public_revision,notice_revision,fields_digest,recipients,stages,deadline_ns,state)
VALUES(?,?,?,?,'',X'','',0,0,'cancelled')`, key.Incarnation, key.Handle, key.Lane, key.PublicRevision)
			return PlannerPermission{State: PlannerPermissionCancelled}, err
		}
		status := row.effective(now)
		if status.State == PlannerPermissionPrepared || status.State == PlannerPermissionAdmitted {
			status.State = PlannerPermissionCancelled
		}
		if status.State == row.State {
			return status, nil
		}
		_, err := tx.ExecContext(ctx, "UPDATE planner_permissions SET state=? WHERE incarnation=? AND handle=?", status.State, key.Incarnation, key.Handle)
		return status, err
	})
}

func (s *Store) withPlannerPermission(ctx context.Context, key PlannerPermissionKey, clock func() time.Time, action func(*sql.Tx, plannerPermissionRow, time.Time) (PlannerPermission, error)) (PlannerPermission, error) {
	if !key.valid() || clock == nil {
		return PlannerPermission{}, ErrPlannerPermission
	}
	tx, err := s.SQL.BeginTx(ctx, nil)
	if err != nil {
		return PlannerPermission{}, err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := readPlannerPermission(ctx, tx, key)
	if err != nil {
		return PlannerPermission{}, err
	}
	result, err := action(tx, row, clock())
	if err != nil {
		return PlannerPermission{}, err
	}
	if err := tx.Commit(); err != nil {
		return PlannerPermission{}, err
	}
	return result, nil
}

type plannerPermissionReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readPlannerPermission(ctx context.Context, tx plannerPermissionReader, key PlannerPermissionKey) (plannerPermissionRow, error) {
	if key.Lane == PublicNativeLane {
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public_native_identity_policy
WHERE id=1 AND active=1 AND revision=?)`, key.PublicRevision).Scan(&allowed); err != nil {
			return plannerPermissionRow{}, err
		}
		if !allowed {
			return plannerPermissionRow{}, ErrPlannerPermission
		}
	}
	var exists int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM account_incarnations WHERE user_id = ? AND incarnation = ?", key.Owner, key.Incarnation).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return plannerPermissionRow{}, ErrPlannerPermission
	}
	if err != nil {
		return plannerPermissionRow{}, err
	}
	var row plannerPermissionRow
	var lane string
	var deadline, publicRevision int64
	err = tx.QueryRowContext(ctx, `SELECT lane,public_revision,notice_revision,fields_digest,recipients,stages,deadline_ns,state
FROM planner_permissions WHERE incarnation = ? AND handle = ?`, key.Incarnation, key.Handle).
		Scan(&lane, &publicRevision, &row.notice, &row.fieldsDigest, &row.recipients, &row.stages, &deadline, &row.State)
	if errors.Is(err, sql.ErrNoRows) {
		return plannerPermissionRow{}, nil
	}
	if err != nil {
		return plannerPermissionRow{}, err
	}
	if lane != key.Lane || publicRevision != key.PublicRevision {
		return plannerPermissionRow{}, ErrPlannerPermission
	}
	if deadline != 0 {
		row.Deadline = time.Unix(0, deadline).UTC()
	}
	return row, nil
}

// CheckPlannerPublication is the last check inside the writer transaction. The
// caller holds the request fence through commit or rollback.
func CheckPlannerPublication(tx *gorm.DB, key PlannerPermissionKey, deadline time.Time, clock func() time.Time) error {
	if !key.valid() || clock == nil {
		return ErrPlannerPermission
	}
	row, err := readPlannerPermission(tx.Statement.Context, tx.Statement.ConnPool, key)
	if err != nil {
		return err
	}
	if row.State != PlannerPermissionAdmitted || !row.Deadline.Equal(deadline) || !clock().Before(deadline) {
		return ErrPlannerPermission
	}
	return nil
}

// SavePermittedPlannerImage attaches a generated image only if the
// planner still has permission at the SQLite publication boundary.
func (s *Store) SavePermittedPlannerImage(ctx context.Context, owner, meal int64, target, imageURL string, final func(*gorm.DB) error) error {
	if final == nil {
		return ErrPlannerPermission
	}
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updated := tx.Model(&Meal{}).Where("meal_id=? AND creator_id=? AND image_status='pending'", meal, owner).
			Updates(map[string]any{"image_status": "ready", "recipeimg": imageURL, "cloudinary_public_id": target})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrPlannerPermission
		}
		return final(tx)
	})
}
