package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/LowGok/my-chef/migrations"
	"gorm.io/gorm"
)

const PublicNativeLane = "public-app"

func publicNativeIdentitySchemaChecksum() string {
	sum := sha256.Sum256([]byte(plannerPermissionSchemaChecksum() + migrations.PublicNativeIdentity))
	return hex.EncodeToString(sum[:])
}

// Drop-and-replace the parent table on one reserved connection, without
// cascading into the existing Preview or Pilot sessions and installations.
func (s *Store) migratePublicNativeIdentity(ctx context.Context) (err error) {
	conn, err := s.SQL.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	defer func() {
		recovery, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, restoreErr := conn.ExecContext(recovery, "PRAGMA foreign_keys=ON")
		var enabled int
		if restoreErr == nil {
			restoreErr = conn.QueryRowContext(recovery, "PRAGMA foreign_keys").Scan(&enabled)
			if restoreErr == nil && enabled != 1 {
				restoreErr = errors.New("could not restore SQLite foreign key enforcement")
			}
		}
		if restoreErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, restoreErr)
		}
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	var enabled int
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enabled); err != nil {
		return err
	}
	if enabled != 0 {
		return errors.New("could not isolate SQLite native family migration")
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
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
	if version != 32 || checksum != plannerPermissionSchemaChecksum() || dirty {
		return errors.New("unexpected schema before public native identity migration")
	}
	if _, err := tx.ExecContext(ctx, migrations.PublicNativeIdentity); err != nil {
		return err
	}
	var violations int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&violations); err != nil {
		return err
	}
	if violations != 0 {
		return errors.New("public native identity migration failed its foreign key check")
	}
	if _, err := tx.ExecContext(ctx, "UPDATE schema_migrations SET version=33,checksum=?,dirty=0 WHERE version=32", publicNativeIdentitySchemaChecksum()); err != nil {
		return err
	}
	return tx.Commit()
}

// PublicNativeIdentityPolicy is independent of the existing Pilot policy.
func (s *Store) PublicNativeIdentityPolicy(ctx context.Context) (NativeIdentityPolicy, error) {
	var p NativeIdentityPolicy
	err := s.SQL.QueryRowContext(ctx, "SELECT revision,active,sync_until,sync_revision FROM public_native_identity_policy WHERE id=1").Scan(&p.Revision, &p.Active, &p.SyncUntil, &p.SyncRevision)
	return p, err
}

type publicProviderSubmission struct {
	cancel context.CancelFunc
}

type publicProviderGate struct {
	policyWrite sync.Mutex
	mu          sync.Mutex
	transitions int
	active      map[*publicProviderSubmission]struct{}
}

// BeginPublicProviderSubmission registers how to stop the provider connection
// before admitting work that can hold the policy read lock.
func (s *Store) BeginPublicProviderSubmission(stop context.CancelFunc) (func(), bool) {
	gate := &s.publicProvider
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if stop == nil || gate.transitions != 0 || !s.PublicNativeIdentityWork.TryRLock() {
		return nil, false
	}
	if gate.active == nil {
		gate.active = make(map[*publicProviderSubmission]struct{})
	}
	submission := &publicProviderSubmission{cancel: stop}
	gate.active[submission] = struct{}{}
	return func() {
		gate.mu.Lock()
		delete(gate.active, submission)
		gate.mu.Unlock()
		s.PublicNativeIdentityWork.RUnlock()
	}, true
}

func (s *Store) stopPublicProviderSubmissions() func() {
	gate := &s.publicProvider
	gate.mu.Lock()
	gate.transitions++
	active := make([]*publicProviderSubmission, 0, len(gate.active))
	for submission := range gate.active {
		active = append(active, submission)
	}
	gate.mu.Unlock()
	for _, submission := range active {
		submission.cancel()
	}
	return func() {
		gate.mu.Lock()
		gate.transitions--
		gate.mu.Unlock()
	}
}

// SetPublicNativeIdentityPolicy is for a trusted operator path only.
func (s *Store) SetPublicNativeIdentityPolicy(ctx context.Context, expected int64, active bool, syncUntil int64, now time.Time) (NativeIdentityPolicy, error) {
	if expected < 0 || syncUntil < 0 || active && syncUntil != 0 || syncUntil != 0 && syncUntil <= now.Unix() {
		return NativeIdentityPolicy{}, errors.New("invalid public native identity policy")
	}
	// Serialize the snapshot, cancellation and write so a stale operator
	// cannot cancel traffic admitted under a newer decision.
	s.publicProvider.policyWrite.Lock()
	defer s.publicProvider.policyWrite.Unlock()
	// A provider send can hold the application connection. Use a separate
	// read-only WAL snapshot for the CAS preflight so an otherwise valid
	// withdrawal can reach the cancellation gate while that send is active.
	reader, err := OpenReadOnly(s.Path)
	if err != nil {
		return NativeIdentityPolicy{}, err
	}
	current, err := reader.PublicNativeIdentityPolicy(ctx)
	closeErr := reader.Close()
	if err != nil {
		return NativeIdentityPolicy{}, err
	}
	if closeErr != nil {
		return NativeIdentityPolicy{}, closeErr
	}
	if current.Revision != expected || syncUntil != 0 && !current.Active {
		return NativeIdentityPolicy{}, errors.New("public native identity policy changed; reconcile current state")
	}
	finishTransition := s.stopPublicProviderSubmissions()
	defer finishTransition()
	s.PublicNativeIdentityWork.Lock()
	defer s.PublicNativeIdentityWork.Unlock()
	next := NativeIdentityPolicy{Revision: expected + 1, Active: active, SyncUntil: syncUntil}
	if syncUntil != 0 {
		next.SyncRevision = expected
	}
	result, err := s.SQL.ExecContext(ctx, `UPDATE public_native_identity_policy SET revision=?,active=?,sync_until=?,sync_revision=?
WHERE id=1 AND revision=? AND (?=0 OR active=1)`, next.Revision, next.Active, next.SyncUntil, next.SyncRevision, expected, syncUntil)
	if err != nil {
		return NativeIdentityPolicy{}, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return NativeIdentityPolicy{}, err
	}
	if rows != 1 {
		return NativeIdentityPolicy{}, errors.New("public native identity policy changed; reconcile current state")
	}
	return next, nil
}

const publicNativePolicyMatch = `p.id=1 AND (
    (?=0 AND active=1 AND revision=?) OR
    (?!=0 AND active=0 AND sync_revision=? AND sync_until=? AND sync_until>unixepoch())
)`

// PublicNativeIdentityAllowed also works inside the credential mutation's
// transaction. Stale or missing persisted policy never authorizes a session.
func PublicNativeIdentityAllowed(db *gorm.DB, revision, until int64) (bool, error) {
	var allowed bool
	err := db.Raw("SELECT EXISTS(SELECT 1 FROM public_native_identity_policy p WHERE "+publicNativePolicyMatch+")", until, revision, until, revision, until).Row().Scan(&allowed)
	return allowed, err
}

type publicNativeIdentityAuthorityKey struct{}
type publicNativeIdentityAuthority struct{ revision, until int64 }

// WithPublicNativeIdentityAuthority is for the verified public ingress. Carry
// its exact authority to transactions that can commit after request admission.
func WithPublicNativeIdentityAuthority(ctx context.Context, revision, until int64) context.Context {
	return context.WithValue(ctx, publicNativeIdentityAuthorityKey{}, publicNativeIdentityAuthority{revision, until})
}

// PublicNativeIdentityOpenRevision is the ingress revision for ordinary actions.
// Shopping's bounded sync authority grants no access to the planner.
func PublicNativeIdentityOpenRevision(ctx context.Context) (int64, bool) {
	authority, ok := ctx.Value(publicNativeIdentityAuthorityKey{}).(publicNativeIdentityAuthority)
	return authority.revision, ok && authority.revision > 0 && authority.until == 0
}

// ClosePublicNativeIdentityOnStartup retires the previous process's permit
// before the public listener or its delivery workers can accept requests.
func (s *Store) ClosePublicNativeIdentityOnStartup(ctx context.Context) error {
	s.publicProvider.policyWrite.Lock()
	defer s.publicProvider.policyWrite.Unlock()
	finishTransition := s.stopPublicProviderSubmissions()
	defer finishTransition()
	s.PublicNativeIdentityWork.Lock()
	defer s.PublicNativeIdentityWork.Unlock()
	var revision int64
	return s.SQL.QueryRowContext(ctx, `UPDATE public_native_identity_policy
SET revision=revision+CASE WHEN active<>0 OR sync_until<>0 OR sync_revision<>0 THEN 1 ELSE 0 END,
    active=0, sync_until=0, sync_revision=0 WHERE id=1 RETURNING revision`).Scan(&revision)
}
