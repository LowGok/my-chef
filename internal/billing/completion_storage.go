package billing

import (
	"context"
	"database/sql"
	"strings"
)

// CheckAppSandboxCompletionStorage verifies the explicit migration for the
// selected private app worker without modifying the protected journal.
func CheckAppSandboxCompletionStorage(ctx context.Context, db *sql.DB, store Store) error {
	var table, schema string
	switch store {
	case Apple:
		table = "billing_apple_sandbox_finishes"
		schema = appleSandboxFinishSchema
	case Play:
		table = "billing_play_sandbox_ack_windows"
		schema = playSandboxAckSchema
	default:
		return ErrStoreUnavailable
	}
	return checkCompletionStorage(ctx, db, table, schema)
}

func checkCompletionStorage(ctx context.Context, db *sql.DB, table, schema string) error {
	var definition string
	if err := db.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?", table).Scan(&definition); err != nil {
		return ErrStoreUnavailable
	}
	// SQLite omits IF NOT EXISTS and the trailing semicolon in sqlite_schema.
	expected := strings.Replace(strings.TrimSpace(schema), "CREATE TABLE IF NOT EXISTS ", "CREATE TABLE ", 1)
	expected = strings.Join(strings.Fields(strings.TrimSuffix(expected, ";")), " ")
	if strings.Join(strings.Fields(definition), " ") != expected {
		return ErrStoreUnavailable
	}
	return nil
}
