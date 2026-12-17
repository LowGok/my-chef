package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/LowGok/my-chef/migrations"
)

func publicBrowserAuthoritySchemaChecksum() string {
	sum := sha256.Sum256([]byte(publicNativeIdentitySchemaChecksum() + migrations.PublicBrowserAuthority))
	return hex.EncodeToString(sum[:])
}

func (s *Store) migratePublicBrowserAuthority(ctx context.Context) error {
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
	if version != 33 || checksum != publicNativeIdentitySchemaChecksum() || dirty {
		return errors.New("unexpected schema before public browser sessions migration")
	}
	if _, err := tx.ExecContext(ctx, migrations.PublicBrowserAuthority); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE schema_migrations SET version=34,checksum=?,dirty=0 WHERE version=33", publicBrowserAuthoritySchemaChecksum()); err != nil {
		return err
	}
	return tx.Commit()
}
