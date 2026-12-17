package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/LowGok/my-chef/internal/billing"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrLifecycleJournal   = errors.New("account lifecycle journal unavailable")
	ErrLifecycleConflict  = errors.New("account lifecycle operation conflicts")
	ErrLifecycleUncertain = errors.New("account deletion intent needs reconciliation")
)

// LifecycleJournal is independent of application snapshots. Startup opens an
// existing binding; only an explicit migration may initialize it.
type LifecycleJournal struct {
	identity       os.FileInfo
	binding        string
	cleanupMu      sync.Mutex
	workMu         sync.Mutex
	billingMu      sync.Mutex
	billingRuntime *billing.Journal
	active         map[string]map[string]context.CancelFunc
	store          *Store
	app            *Store
	Path           string
}

type lifecycleDeletion struct {
	Operation   string `gorm:"primaryKey"`
	Incarnation string
	State       string
	CreatedNS   int64
}

func (lifecycleDeletion) TableName() string { return "lifecycle_deletions" }

type LifecycleWork struct {
	DeliveryType string
	Purpose      string
	Provider     string
	CleanupNS    int64
	Root         string
	StartedNS    int64
	Finished     bool
	Confirmed    bool
	ID           string `gorm:"primaryKey"`
	Incarnation  string
	Kind         string
	Target       string
	State        string
	Attempts     int
	NextNS       int64
	Code         string
}

func (LifecycleWork) TableName() string { return "lifecycle_work" }

const lifecycleJournalSchema = `
CREATE TABLE lifecycle_journal_meta(singleton INTEGER PRIMARY KEY CHECK(singleton=1), version INTEGER NOT NULL CHECK(version=1), binding TEXT NOT NULL CHECK(length(binding)=32)) STRICT;
CREATE TRIGGER lifecycle_journal_binding_immutable BEFORE UPDATE ON lifecycle_journal_meta BEGIN SELECT RAISE(ABORT,'immutable lifecycle binding'); END;
CREATE TRIGGER lifecycle_journal_binding_required BEFORE DELETE ON lifecycle_journal_meta BEGIN SELECT RAISE(ABORT,'required lifecycle binding'); END;
CREATE TABLE lifecycle_deletions(operation TEXT PRIMARY KEY NOT NULL CHECK(length(operation)=32),incarnation TEXT NOT NULL CHECK(length(incarnation)=32),state TEXT NOT NULL CHECK(state IN ('prepared','committed','cancelled')),created_ns INTEGER NOT NULL) STRICT;
CREATE UNIQUE INDEX lifecycle_active_incarnation ON lifecycle_deletions(incarnation) WHERE state!='cancelled';
CREATE TRIGGER lifecycle_marker_immutable BEFORE UPDATE ON lifecycle_deletions WHEN OLD.state='committed' BEGIN SELECT RAISE(ABORT,'immutable deletion marker'); END;
CREATE TRIGGER lifecycle_marker_required BEFORE DELETE ON lifecycle_deletions BEGIN SELECT RAISE(ABORT,'required deletion record'); END;
CREATE TABLE lifecycle_work(id TEXT PRIMARY KEY NOT NULL CHECK(length(id)=32),incarnation TEXT NOT NULL CHECK(length(incarnation)=32),kind TEXT NOT NULL CHECK(kind IN ('image','trace')),target TEXT NOT NULL CHECK(length(target) BETWEEN 1 AND 4096),state TEXT NOT NULL CHECK(state IN ('reserved','uploading','live','deleting','review')),attempts INTEGER NOT NULL DEFAULT 0,next_ns INTEGER NOT NULL DEFAULT 0,code TEXT NOT NULL DEFAULT '',root TEXT NOT NULL DEFAULT '',started_ns INTEGER NOT NULL DEFAULT 0,finished INTEGER NOT NULL DEFAULT 0,confirmed INTEGER NOT NULL DEFAULT 0,provider TEXT NOT NULL DEFAULT 'fixture',cleanup_ns INTEGER NOT NULL DEFAULT 0,UNIQUE(kind,provider,target)) STRICT;
CREATE INDEX lifecycle_work_owner ON lifecycle_work(incarnation,state);
`

func opaqueLifecycleID(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 16 && hex.EncodeToString(decoded) == value
}

func (s *Store) InitializeLifecycleJournal(ctx context.Context, path string) (*LifecycleJournal, error) {
	return s.lifecycleJournal(ctx, path, true, false, false)
}
func (s *Store) OpenLifecycleJournal(ctx context.Context, path string) (*LifecycleJournal, error) {
	return s.lifecycleJournal(ctx, path, false, false, false)
}
func (s *Store) OpenLifecycleJournalReadOnly(ctx context.Context, path string) (*LifecycleJournal, error) {
	return s.lifecycleJournal(ctx, path, false, true, false)
}
func validateLifecycleJournal(ctx context.Context, external *Store, binding string, allowLegacy bool) error {
	var saved string
	var version int
	if err := external.SQL.QueryRowContext(ctx, "SELECT version,binding FROM lifecycle_journal_meta WHERE singleton=1").Scan(&version, &saved); err != nil || version != 3 && (!allowLegacy || version != 1 && version != 2) || saved != binding {
		return ErrLifecycleJournal
	}
	var hasDeletionTable bool
	if err := external.SQL.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='lifecycle_deletions')").Scan(&hasDeletionTable); err != nil || !hasDeletionTable {
		return ErrLifecycleJournal
	}
	for _, query := range []string{
		"SELECT operation,incarnation,state,created_ns FROM lifecycle_deletions LIMIT 0",
		"SELECT id,incarnation,kind,target,root,provider,started_ns,finished,confirmed,cleanup_ns FROM lifecycle_work LIMIT 0",
	} {
		rows, err := external.SQL.QueryContext(ctx, query)
		if err != nil {
			return ErrLifecycleJournal
		}
		_ = rows.Close()
	}
	if version >= 2 {
		rows, err := external.SQL.QueryContext(ctx, "SELECT delivery_type,purpose FROM lifecycle_work LIMIT 0")
		if err != nil {
			return ErrLifecycleJournal
		}
		_ = rows.Close()
	}
	if version == 3 {
		for _, query := range []string{
			"SELECT high_water,next_sequence,checkpoint,complete FROM newsletter_identity_key LIMIT 0",
			"SELECT user_id,incarnation,class,ownership_epoch,sequence FROM newsletter_identity_registry LIMIT 0",
			"SELECT operation,sequence,record_json,record_hash FROM newsletter_identity_intents LIMIT 0",
		} {
			rows, err := external.SQL.QueryContext(ctx, query)
			if err != nil {
				return ErrLifecycleJournal
			}
			_ = rows.Close()
		}
	}
	if err := external.validateIntegrity(ctx); err != nil {
		return ErrLifecycleJournal
	}
	return nil
}

// CheckLifecycleMigrationPair is read-only and accepts known lifecycle layouts
// before the primary schema is upgraded. The operator holds both file locks.
func (s *Store) CheckLifecycleMigrationPair(ctx context.Context, path string) error {
	return s.checkLifecycleMigrationPair(ctx, path, false)
}

func (s *Store) checkLifecycleMigrationPair(ctx context.Context, path string, migratingBilling bool) error {
	version, err := s.migrationStartVersion(ctx)
	if err != nil {
		return err
	}
	absolute, err := filepath.Abs(path)
	if err != nil || absolute == s.Path {
		return ErrLifecycleJournal
	}
	info, statErr := os.Lstat(absolute)
	missing := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !missing {
		return ErrLifecycleJournal
	}
	var hasBinding bool
	if err := s.SQL.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='lifecycle_binding')").Scan(&hasBinding); err != nil {
		return ErrLifecycleJournal
	}
	const firstLifecycleSchema = 12
	if hasBinding != (version >= firstLifecycleSchema) {
		return ErrLifecycleJournal
	}
	if !hasBinding {
		if missing {
			return nil
		}
		return ErrLifecycleJournal
	}
	var binding, stage string
	if err := s.SQL.QueryRowContext(ctx, "SELECT binding,stage FROM lifecycle_binding WHERE singleton=1").Scan(&binding, &stage); err != nil || !opaqueLifecycleID(binding) {
		return ErrLifecycleJournal
	}
	if missing {
		if stage == "new" {
			return nil
		}
		return ErrLifecycleJournal
	}
	journal, err := s.openLifecycleProbe(ctx, absolute, info, binding, true)
	if err != nil {
		return err
	}
	defer func() { _ = journal.Close() }()
	if !migratingBilling {
		hasBilling, err := hasBillingStorage(ctx, journal.SQL)
		if err != nil || hasBilling && billing.CheckRuntimeStorage(ctx, journal.SQL) != nil {
			return ErrLifecycleJournal
		}
	}
	// A matching binding is insufficient when the journal predates deletion
	// proofs present in the authoritative primary.
	rows, err := s.SQL.QueryContext(ctx, "SELECT operation,incarnation FROM lifecycle_operations")
	if err != nil {
		return ErrLifecycleJournal
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var operation, incarnation string
		var retained bool
		if err := rows.Scan(&operation, &incarnation); err != nil {
			return ErrLifecycleJournal
		}
		if err := journal.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM lifecycle_deletions
WHERE operation=? AND incarnation=? AND state IN ('prepared','committed'))`, operation, incarnation).Scan(&retained); err != nil || !retained {
			return ErrLifecycleJournal
		}
	}
	return rows.Err()
}

// MigratePremiumJournal holds the same pair locks as ordinary app upgrades.
// The primary remains read-only. Only the matching journal schema can change.
func MigratePremiumJournal(ctx context.Context, primary, path string) error {
	primary, primaryInfo, err := premiumMigrationFile(primary)
	if err != nil {
		return err
	}
	path, journalInfo, err := premiumMigrationFile(path)
	if err != nil || os.SameFile(primaryInfo, journalInfo) {
		return ErrLifecycleJournal
	}
	unlockApp, err := LockApplication(primary)
	if err != nil {
		return err
	}
	defer unlockApp()
	unlockJournal, err := LockApplication(path)
	if err != nil {
		return err
	}
	defer unlockJournal()

	_, currentPrimary, err := premiumMigrationFile(primary)
	if err != nil || !os.SameFile(primaryInfo, currentPrimary) {
		return ErrLifecycleJournal
	}
	_, currentJournal, err := premiumMigrationFile(path)
	if err != nil || !os.SameFile(journalInfo, currentJournal) {
		return ErrLifecycleJournal
	}
	source, err := OpenReadOnly(primary)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	if err := source.checkLifecycleMigrationPair(ctx, path, true); err != nil {
		return err
	}
	journal, err := source.lifecycleJournal(ctx, path, false, false, true)
	if err != nil {
		return err
	}
	defer func() { _ = journal.Close() }()
	if !os.SameFile(journalInfo, journal.identity) {
		return ErrLifecycleJournal
	}
	if err := billing.Migrate(ctx, journal.store.SQL); err != nil {
		return ErrLifecycleJournal
	}
	return nil
}

// Database and lock names must stay paired. A second name for the same
// database can otherwise use different lock and SQLite sidecar files.
func premiumMigrationFile(path string) (string, os.FileInfo, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", nil, ErrLifecycleJournal
	}
	directory, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return "", nil, ErrLifecycleJournal
	}
	canonical := filepath.Join(directory, filepath.Base(absolute))
	info, err := os.Lstat(canonical)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil, ErrLifecycleJournal
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return "", nil, ErrLifecycleJournal
	}
	return canonical, info, nil
}

func (s *Store) openLifecycleProbe(ctx context.Context, path string, info os.FileInfo, binding string, allowLegacy bool) (*Store, error) {
	appInfo, err := os.Stat(s.Path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || os.SameFile(info, appInfo) {
		return nil, ErrLifecycleJournal
	}
	probe, err := OpenReadOnly(path)
	if err != nil {
		return nil, ErrLifecycleJournal
	}
	if err = validateLifecycleJournal(ctx, probe, binding, allowLegacy); err != nil {
		_ = probe.Close()
		return nil, err
	}
	return probe, nil
}

func (s *Store) lifecycleJournal(ctx context.Context, path string, initialize, readOnly, priorSnapshot bool) (*LifecycleJournal, error) {
	if err := s.checkSchema(ctx, priorSnapshot); err != nil {
		return nil, ErrLifecycleJournal
	}
	absolute, err := filepath.Abs(path)
	if err != nil || absolute == s.Path {
		return nil, ErrLifecycleJournal
	}
	var binding, stage string
	if err = s.SQL.QueryRowContext(ctx, "SELECT binding,stage FROM lifecycle_binding WHERE singleton=1").Scan(&binding, &stage); err != nil || !opaqueLifecycleID(binding) {
		return nil, ErrLifecycleJournal
	}
	if !initialize && stage != "ready" {
		return nil, ErrLifecycleJournal
	}
	info, statErr := os.Lstat(absolute)
	fresh := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !fresh {
		return nil, ErrLifecycleJournal
	}
	if fresh && (!initialize || stage != "new") {
		return nil, ErrLifecycleJournal
	}
	var external *Store
	if !fresh {
		// Check an existing candidate before changing SQLite pragmas.
		probe, e := s.openLifecycleProbe(ctx, absolute, info, binding, initialize)
		if e != nil {
			return nil, e
		}
		if readOnly {
			external = probe
		} else {
			_ = probe.Close()
			external, err = Open(absolute, false)
		}
	} else {
		result, e := s.SQL.ExecContext(ctx, "UPDATE lifecycle_binding SET stage='prepared' WHERE singleton=1 AND stage='new'")
		if e != nil {
			return nil, ErrLifecycleJournal
		}
		affected, e := result.RowsAffected()
		if e != nil || affected != 1 {
			return nil, ErrLifecycleJournal
		}
		stage = "prepared"
		file, e := os.OpenFile(absolute, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return nil, ErrLifecycleJournal
		}
		if e = file.Close(); e != nil {
			return nil, ErrLifecycleJournal
		}
		external, err = Open(absolute, false)
	}
	if err != nil || external == nil {
		return nil, ErrLifecycleJournal
	}
	ok := false
	defer func() {
		if !ok {
			_ = external.Close()
		}
	}()
	if !readOnly {
		if _, err = external.SQL.ExecContext(ctx, "PRAGMA synchronous=FULL; PRAGMA secure_delete=ON"); err != nil {
			return nil, ErrLifecycleJournal
		}
	}
	if fresh {
		if err = external.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(lifecycleJournalSchema).Error; err != nil {
				return err
			}
			return tx.Exec("INSERT INTO lifecycle_journal_meta VALUES(1,1,?)", binding).Error
		}); err != nil {
			return nil, ErrLifecycleJournal
		}
	}
	if initialize {
		if err = migratePersonalPhotoJournal(ctx, external); err != nil {
			return nil, ErrLifecycleJournal
		}
		if err = migrateNewsletterIdentityJournal(ctx, external); err != nil {
			return nil, ErrLifecycleJournal
		}
	}
	if err = validateLifecycleJournal(ctx, external, binding, false); err != nil {
		return nil, err
	}
	if fresh {
		directory, err := os.Open(filepath.Dir(absolute))
		if err != nil {
			return nil, ErrLifecycleJournal
		}
		err = directory.Sync()
		_ = directory.Close()
		if err != nil {
			return nil, ErrLifecycleJournal
		}
	}
	if initialize && stage != "ready" {
		if stage == "new" {
			if _, err = s.SQL.ExecContext(ctx, "UPDATE lifecycle_binding SET stage='prepared' WHERE singleton=1 AND stage='new'"); err != nil {
				return nil, ErrLifecycleJournal
			}
		}
		if _, err = s.SQL.ExecContext(ctx, "UPDATE lifecycle_binding SET stage='ready' WHERE singleton=1 AND stage='prepared'"); err != nil {
			return nil, ErrLifecycleJournal
		}
	}
	identity, err := os.Lstat(absolute)
	if err != nil {
		return nil, ErrLifecycleJournal
	}
	ok = true
	j := &LifecycleJournal{store: external, app: s, Path: absolute, identity: identity, binding: binding}
	if !readOnly {
		s.newsletterJournal.Store(j)
	}
	return j, nil
}
func (j *LifecycleJournal) CheckAvailable(ctx context.Context) error {
	current, err := os.Lstat(j.Path)
	if err != nil || !current.Mode().IsRegular() || current.Mode().Perm()&0077 != 0 || j.identity == nil || !os.SameFile(current, j.identity) {
		return ErrLifecycleJournal
	}
	var binding string
	if err := j.store.SQL.QueryRowContext(ctx, "SELECT binding FROM lifecycle_journal_meta WHERE singleton=1").Scan(&binding); err != nil || binding != j.binding {
		return ErrLifecycleJournal
	}
	return nil
}

// Billing starts the same runtime used by the public subscriber service.
func (j *LifecycleJournal) Billing(ctx context.Context) (*billing.Journal, error) {
	if j == nil {
		return nil, ErrLifecycleJournal
	}
	return j.StartPremiumRuntime(ctx, j.app)
}

// StartPremiumRuntime binds configured subscribers to this application's
// protected journal. The startup caller owns the primary and journal locks.
func (j *LifecycleJournal) StartPremiumRuntime(ctx context.Context, primary *Store) (*billing.Journal, error) {
	if j == nil || primary == nil || j.app != primary {
		return nil, ErrLifecycleJournal
	}
	j.billingMu.Lock()
	defer j.billingMu.Unlock()
	if err := j.CheckReady(ctx); err != nil {
		return nil, err
	}
	if j.billingRuntime != nil {
		if err := j.billingRuntime.CurrentRuntime(ctx); err != nil {
			return nil, err
		}
		return j.billingRuntime, nil
	}
	runtime, err := billing.StartRuntime(ctx, j.store.SQL)
	if err != nil {
		return nil, err
	}
	j.billingRuntime = runtime
	return runtime, nil
}

// WithLiveBillingOwner checks the original application's authority before a commit.
func (j *LifecycleJournal) WithLiveBillingOwner(ctx context.Context, inc string, commit func() error) error {
	return j.withLiveBillingOwner(ctx, inc, commit, false)
}

// WithLiveSandboxBillingOwner restricts this authority to verified fixture accounts.
func (j *LifecycleJournal) WithLiveSandboxBillingOwner(ctx context.Context, inc string, commit func() error) error {
	return j.withLiveBillingOwner(ctx, inc, commit, true)
}

func (j *LifecycleJournal) withLiveBillingOwner(ctx context.Context, inc string, commit func() error, syntheticOnly bool) error {
	if commit == nil {
		return billing.ErrPurchaseBinding
	}
	release, err := j.BeginPremiumAccount(ctx, inc)
	if errors.Is(err, ErrAccountAccess) {
		return billing.ErrPurchaseBinding
	}
	if err != nil {
		return err
	}
	defer release()
	current, err := os.Stat(j.app.Path)
	if err != nil {
		return ErrLifecycleUncertain
	}
	if _, _, err := j.app.originalFile(current); err != nil {
		return err
	}
	j.billingMu.Lock()
	runtime := j.billingRuntime
	j.billingMu.Unlock()
	if runtime == nil {
		return ErrLifecycleJournal
	}
	if err := runtime.CurrentRuntime(ctx); err != nil {
		return err
	}
	if syntheticOnly {
		var email string
		err := j.app.SQL.QueryRowContext(ctx, `SELECT u.email FROM account_incarnations a JOIN users u ON u.user_id=a.user_id
WHERE a.incarnation=? AND u.email_verified_at>0 AND u.isNewsletterOnly=0`, inc).Scan(&email)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !IsSyntheticFixtureEmail(email) {
			return billing.ErrPurchaseBinding
		}
		if err != nil {
			return ErrLifecycleJournal
		}
	}
	return commit()
}

// BeginPremiumAccount protects the original account across a worker commit or
// the bounded submission of a store completion request. Deletion and
// restore use the exclusive side of AccountWork.
func (j *LifecycleJournal) BeginPremiumAccount(ctx context.Context, owner string) (func(), error) {
	if j == nil || j.app == nil || !opaqueLifecycleID(owner) {
		return nil, ErrAccountAccess
	}
	j.app.AccountWork.RLock()
	release := j.app.AccountWork.RUnlock
	if err := j.CheckReady(ctx); err != nil {
		release()
		return nil, err
	}
	var live bool
	err := j.app.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_incarnations a JOIN users u ON u.user_id=a.user_id
 WHERE a.incarnation=? AND u.email_verified_at>0 AND u.isNewsletterOnly=0)`, owner).Scan(&live)
	if err != nil || !live {
		release()
		return nil, ErrAccountAccess
	}
	var deleted bool
	err = j.store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM lifecycle_deletions
 WHERE incarnation=? AND state!='cancelled')`, owner).Scan(&deleted)
	if err != nil || deleted {
		release()
		return nil, ErrAccountAccess
	}
	return release, nil
}

func (j *LifecycleJournal) Close() error {
	j.app.newsletterJournal.CompareAndSwap(j, nil)
	j.workMu.Lock()
	var cancellations []context.CancelFunc
	for _, group := range j.active {
		for _, cancel := range group {
			cancellations = append(cancellations, cancel)
		}
	}
	j.active = nil
	j.workMu.Unlock()
	for _, cancel := range cancellations {
		cancel()
	}
	return j.store.Close()
}

// CheckReady excludes unresolved cross-database operations from new identity work.
func (j *LifecycleJournal) CheckReady(ctx context.Context) error {
	if err := j.CheckAvailable(ctx); err != nil {
		return err
	}
	var pending int64
	if err := j.store.DB.WithContext(ctx).Model(&lifecycleDeletion{}).Where("state='prepared'").Count(&pending).Error; err != nil {
		return ErrLifecycleJournal
	}
	if pending != 0 {
		return ErrLifecycleUncertain
	}
	return j.checkNewsletterIdentityJournalReady(ctx)
}

func (j *LifecycleJournal) PrepareDeletion(ctx context.Context, operation, incarnation string) error {
	if err := j.CheckAvailable(ctx); err != nil {
		return err
	}
	if !opaqueLifecycleID(operation) || !opaqueLifecycleID(incarnation) {
		return ErrLifecycleConflict
	}
	return j.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var old lifecycleDeletion
		err := tx.Where("operation = ?", operation).Take(&old).Error
		if err == nil {
			if old.Incarnation != incarnation || old.State == "cancelled" {
				return ErrLifecycleConflict
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrLifecycleJournal
		}
		row := lifecycleDeletion{Operation: operation, Incarnation: incarnation, State: "prepared", CreatedNS: time.Now().UnixNano()}
		if err = tx.Create(&row).Error; err != nil {
			return ErrLifecycleConflict
		}
		return nil
	})
}

func (j *LifecycleJournal) prepareDeletion(ctx context.Context, operation, incarnation string, origin deletionOrigin) error {
	if err := j.CheckAvailable(ctx); err != nil {
		return err
	}
	if origin.baseline == nil {
		return j.PrepareDeletion(ctx, operation, incarnation)
	}
	if !opaqueLifecycleID(operation) || !opaqueLifecycleID(incarnation) {
		return ErrLifecycleConflict
	}
	return j.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var pending bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM lifecycle_deletions WHERE state='prepared')").Row().Scan(&pending); err != nil {
			return ErrLifecycleJournal
		}
		if pending {
			return ErrLifecycleUncertain
		}
		generation, err := randomLifecycleID()
		if err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO billing_app_origins(device,inode,lifecycle_binding,path_scope,generation) VALUES(?,?,?,?,?)
 ON CONFLICT(device,inode,lifecycle_binding,path_scope) DO NOTHING`, origin.device, origin.inode, j.binding, origin.pathScope, generation).Error; err != nil {
			return ErrLifecycleJournal
		}
		if err := tx.Raw(`SELECT generation FROM billing_app_origins WHERE device=? AND inode=? AND lifecycle_binding=? AND path_scope=?`,
			origin.device, origin.inode, j.binding, origin.pathScope).Row().Scan(&generation); err != nil {
			return ErrLifecycleJournal
		}
		row := lifecycleDeletion{Operation: operation, Incarnation: incarnation, State: "prepared", CreatedNS: time.Now().UnixNano()}
		if err = tx.Create(&row).Error; err != nil {
			return ErrLifecycleConflict
		}
		if err := tx.Exec(`INSERT INTO billing_deletion_origins(operation,generation,baseline) VALUES(?,?,?)`, operation, generation, origin.baseline).Error; err != nil {
			return ErrLifecycleJournal
		}
		return nil
	})
}

func (j *LifecycleJournal) deletionProof(ctx context.Context, operation, incarnation string) (bool, error) {
	var saved string
	err := j.app.SQL.QueryRowContext(ctx, "SELECT incarnation FROM lifecycle_operations WHERE operation=?", operation).Scan(&saved)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, ErrLifecycleJournal
	}
	return saved == incarnation, nil
}
func (j *LifecycleJournal) finishDeletion(ctx context.Context, operation, state string) error {
	if err := j.CheckAvailable(ctx); err != nil {
		return err
	}
	var row lifecycleDeletion
	if err := j.store.DB.WithContext(ctx).Where("operation = ?", operation).Take(&row).Error; err != nil {
		return ErrLifecycleJournal
	}
	if row.State == state {
		return nil
	}
	if row.State != "prepared" {
		return ErrLifecycleConflict
	}
	hasBilling, err := hasBillingStorage(ctx, j.store.SQL)
	if err != nil {
		return err
	}
	if hasBilling {
		var bound bool
		err := j.store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_deletion_origins WHERE operation=?)`,
			operation).Scan(&bound)
		if err != nil {
			return ErrLifecycleJournal
		}
		if bound {
			if err := j.deletionOriginMatches(ctx, operation); err != nil {
				return err
			}
		}
	}
	proof, err := j.deletionProof(ctx, operation, row.Incarnation)
	if err != nil {
		return err
	}
	if state == "committed" && !proof || state == "cancelled" && proof {
		return ErrLifecycleUncertain
	}
	tx, err := j.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		return ErrLifecycleJournal
	}
	defer func() { _ = tx.Rollback() }()
	if state == "committed" && hasBilling {
		if err := billing.PurgeForDeletion(ctx, tx, operation, row.Incarnation); err != nil {
			return ErrLifecycleJournal
		}
	}
	result, err := tx.ExecContext(ctx, "UPDATE lifecycle_deletions SET state=? WHERE operation=? AND state='prepared'", state, operation)
	if err != nil {
		return ErrLifecycleJournal
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrLifecycleConflict
	}
	if hasBilling {
		if _, err := tx.ExecContext(ctx, `DELETE FROM billing_deletion_origins WHERE operation=?`, operation); err != nil {
			return ErrLifecycleJournal
		}
	}
	if err := tx.Commit(); err != nil {
		return ErrLifecycleJournal
	}
	return nil
}

// Partial billing storage still requires explicit recovery or migration.
func hasBillingStorage(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var present bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE lower(name) GLOB 'billing_*')").Scan(&present); err != nil {
		return false, ErrLifecycleJournal
	}
	return present, nil
}
func (j *LifecycleJournal) CommitDeletion(ctx context.Context, operation string) error {
	return j.finishDeletion(ctx, operation, "committed")
}

// cancelRolledBackDeletion is only used after this process successfully rolls
// back the original open app transaction. Startup never infers cancellation.
func (j *LifecycleJournal) cancelRolledBackDeletion(ctx context.Context, operation string) error {
	return j.finishDeletion(ctx, operation, "cancelled")
}
func (j *LifecycleJournal) ReconcileIntents(ctx context.Context) error {
	var rows []lifecycleDeletion
	if err := j.store.DB.WithContext(ctx).Where("state = 'prepared'").Find(&rows).Error; err != nil {
		return ErrLifecycleJournal
	}
	for _, row := range rows {
		proof, err := j.deletionProof(ctx, row.Operation, row.Incarnation)
		if err != nil {
			return err
		}
		if !proof {
			return ErrLifecycleUncertain
		}
		if err = j.CommitDeletion(ctx, row.Operation); err != nil {
			return err
		}
	}
	return nil
}
func (j *LifecycleJournal) IsDeleted(ctx context.Context, incarnation string) (bool, error) {
	var count int64
	if err := j.store.DB.WithContext(ctx).Model(&lifecycleDeletion{}).Where("incarnation = ? AND state = 'committed'", incarnation).Count(&count).Error; err != nil {
		return false, ErrLifecycleJournal
	}
	return count != 0, nil
}

func (j *LifecycleJournal) ReserveWork(ctx context.Context, id, incarnation, kind, target string) error {
	if kind != "image" {
		return ErrLifecycleConflict
	}
	return j.reserveLifecycleWork(ctx, LifecycleWork{ID: id, Incarnation: incarnation, Kind: kind, Target: target, Provider: "fixture", State: "reserved"})
}
func (j *LifecycleJournal) reserveLifecycleWork(ctx context.Context, work LifecycleWork, replay ...bool) error {
	if work.DeliveryType == "" {
		work.DeliveryType = "upload"
	}
	if work.Purpose == "" {
		work.Purpose = "account"
	}
	if err := j.CheckAvailable(ctx); err != nil {
		return err
	}
	if !opaqueLifecycleID(work.ID) || !opaqueLifecycleID(work.Incarnation) || (work.Kind != "image" && work.Kind != "trace") || len(work.Target) == 0 || len(work.Target) > 4096 {
		return ErrLifecycleConflict
	}
	if work.Kind == "trace" && !traceTargetShape(work.Root, work.Target) {
		return ErrLifecycleConflict
	}
	if work.DeliveryType != "upload" && work.DeliveryType != "authenticated" || work.Purpose != "account" && work.Purpose != "personal" || work.Purpose == "personal" && (work.Kind != "image" || work.DeliveryType != "authenticated" || !validPersonalTarget(work.Target)) {
		return ErrLifecycleConflict
	}
	return j.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var deleted int64
		if err := tx.Model(&lifecycleDeletion{}).Where("incarnation=? AND state!='cancelled'", work.Incarnation).Count(&deleted).Error; err != nil {
			return ErrLifecycleJournal
		}
		if deleted != 0 {
			var committed int64
			if len(replay) == 0 || !replay[0] {
				return ErrAccountAccess
			}
			if err := tx.Model(&lifecycleDeletion{}).Where("incarnation=? AND state='committed'", work.Incarnation).Count(&committed).Error; err != nil || committed != 1 {
				return ErrAccountAccess
			}
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&work)
		if result.Error != nil {
			return ErrLifecycleJournal
		}
		if result.RowsAffected == 1 {
			return nil
		}
		var old LifecycleWork
		if err := tx.Where("id=?", work.ID).Take(&old).Error; err != nil {
			return ErrLifecycleConflict
		}
		if old.Incarnation != work.Incarnation || old.Kind != work.Kind || old.Target != work.Target || old.Root != work.Root || old.Provider != work.Provider || old.DeliveryType != work.DeliveryType || old.Purpose != work.Purpose {
			return ErrLifecycleConflict
		}
		return nil
	})
}

func (j *LifecycleJournal) WorkFor(ctx context.Context, incarnation string) ([]LifecycleWork, error) {
	var work []LifecycleWork
	if err := j.store.DB.WithContext(ctx).Where("incarnation = ?", incarnation).Order("id").Find(&work).Error; err != nil {
		return nil, ErrLifecycleJournal
	}
	return work, nil
}
func (j *LifecycleJournal) CompleteWork(ctx context.Context, id string) error {
	var work LifecycleWork
	if err := j.store.DB.WithContext(ctx).Where("id=?", id).Take(&work).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return ErrLifecycleJournal
	}
	if work.Purpose == "personal" {
		if err := j.app.DB.WithContext(ctx).Where(`target=? AND binding=? AND delivery_type=? AND NOT (`+personalPhotoReferences+`)`, work.Target, work.Provider, work.DeliveryType).Delete(&PersonalPhotoAsset{}).Error; err != nil {
			return ErrLifecycleJournal
		}
	}
	if err := j.store.DB.WithContext(ctx).Where("id = ?", id).Delete(&LifecycleWork{}).Error; err != nil {
		return ErrLifecycleJournal
	}
	var busy, log, done int
	if err := j.store.SQL.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &done); err != nil || busy != 0 {
		return ErrLifecycleJournal
	}
	return nil
}
