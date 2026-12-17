package billing

import (
	"context"
	"database/sql"
)

const runtimeSchema = `
CREATE TABLE IF NOT EXISTS billing_runtime(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), generation TEXT NOT NULL UNIQUE CHECK(length(generation)=36)
) STRICT;
CREATE TABLE IF NOT EXISTS billing_runtime_proofs(
 environment TEXT NOT NULL, store TEXT NOT NULL, proof TEXT NOT NULL, generation TEXT NOT NULL,
 PRIMARY KEY(environment,store,proof),
 FOREIGN KEY(environment,store,proof) REFERENCES billing_periods(environment,store,proof) ON DELETE CASCADE
) STRICT;
`

const advanceRuntimeSQL = `INSERT INTO billing_runtime(singleton,generation) VALUES(1,?)
 ON CONFLICT(singleton) DO UPDATE SET generation=excluded.generation`

// Remove old leases and make purchases due while keeping pending notice
// references and their backoff.
var resetRuntimeWorkSQL = []string{
	`DELETE FROM billing_runtime_proofs`,
	`DELETE FROM billing_cancel_challenges`,
	`DELETE FROM billing_apple_enrollments`,
	`DELETE FROM billing_public_apple_launch_challenges`,
	`UPDATE billing_play_polls SET lease='',lease_ns=0,due_ns=0`,
	`UPDATE billing_play_notices SET lease='',lease_ns=0 WHERE state='ready'`,
	`UPDATE billing_apple_notices SET lease='',lease_ns=0 WHERE state='ready'`,
	`UPDATE billing_apple_polls SET lease='',lease_ns=0,due_ns=0`,
}

func requireRuntimeRegistry(ctx context.Context, db reader) error {
	primary, err := appleAttestedKeysPrimary(ctx, db)
	if err != nil || primary != scopedAppleKeyPrimary {
		return ErrStoreUnavailable
	}
	return nil
}

// CheckRuntimeStorage checks that the protected journal can start billing
// without writing a runtime generation or changing pending work.
func CheckRuntimeStorage(ctx context.Context, db *sql.DB) error {
	return checkRuntimeStorage(ctx, db)
}

func checkRuntimeStorage(ctx context.Context, db interface {
	reader
	PrepareContext(context.Context, string) (*sql.Stmt, error)
}) error {
	if err := checkStorage(ctx, db); err != nil {
		return err
	}
	if err := requireRuntimeRegistry(ctx, db); err != nil {
		return err
	}
	// Compile the actual writes against the bound schema. Preparation
	// checks the referenced columns and conflict targets without stepping
	// any of the statements on the read-only restore connection.
	for _, query := range append([]string{advanceRuntimeSQL, savePublicAppleLaunchChallengeSQL,
		consumePublicAppleLaunchChallengeSQL, savePublicApplePermitSQL}, resetRuntimeWorkSQL...) {
		stmt, err := db.PrepareContext(ctx, query)
		if err != nil {
			return ErrStoreUnavailable
		}
		if err := stmt.Close(); err != nil {
			return ErrStoreUnavailable
		}
	}
	return nil
}

// StartRuntime is called under the app and protected journal locks. Its
// generation is never copied into an app snapshot. Previously verified sale
// records stay intact, but a new runtime requires a fresh provider lookup.
func StartRuntime(ctx context.Context, db *sql.DB) (*Journal, error) {
	generation, err := binding()
	if err != nil {
		return nil, err
	}
	err = transaction(ctx, db, func(tx *sql.Tx) error {
		if err := checkRuntimeStorage(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, advanceRuntimeSQL, generation); err != nil {
			return err
		}
		for _, query := range resetRuntimeWorkSQL {
			if _, err := tx.ExecContext(ctx, query); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Journal{db: db, generation: generation}, nil
}

const currentGenerationSQL = `COALESCE((SELECT generation FROM billing_runtime WHERE singleton=1),'')`

func (j *Journal) requireRuntime(ctx context.Context, db reader) error {
	var saved string
	if err := db.QueryRowContext(ctx, "SELECT "+currentGenerationSQL).Scan(&saved); err != nil {
		return err
	}
	if saved != j.generation {
		return ErrUnresolved
	}
	return nil
}

// CurrentRuntime fences a worker or HTTP operation that was prepared before a
// restore. The journal repeats the check under its payment write transaction.
func (j *Journal) CurrentRuntime(ctx context.Context) error {
	return j.requireRuntime(ctx, j.db)
}

func (j *Journal) pendingRuntimeVerification(ctx context.Context, db reader, owner string, env Environment) (bool, error) {
	if j.generation == "" {
		return false, nil
	}
	var pending bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_subscriptions s WHERE s.incarnation=? AND s.environment=?
 AND NOT EXISTS(SELECT 1 FROM billing_periods p JOIN billing_runtime_proofs f USING(environment,store,proof)
 WHERE p.environment=s.environment AND p.store=s.store AND p.subscription=s.subscription AND f.generation=?))`,
		owner, env, j.generation).Scan(&pending)
	return pending, err
}

func (j *Journal) confirmRuntimeProof(ctx context.Context, tx *sql.Tx, p VerifiedPeriod) error {
	if j.generation == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO billing_runtime_proofs(environment,store,proof,generation) VALUES(?,?,?,?)
 ON CONFLICT(environment,store,proof) DO UPDATE SET generation=excluded.generation`,
		p.Environment, p.Store, p.Transaction, j.generation)
	return err
}
