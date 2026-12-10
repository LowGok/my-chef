package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LowGok/my-chef/internal/store"
	"github.com/LowGok/my-chef/migrations"
)

func runPairUpgrade(t *testing.T, primary, journal string) error {
	t.Helper()
	args := os.Args
	defer func() { os.Args = args }()
	os.Args = []string{"mychef-migrate", "up", "--db", primary, "--lifecycle-db", journal}
	for _, name := range []string{
		"MYCHEF_EMAIL_PROOF_KEYS_FILE",
		"MYCHEF_NEWSLETTER_MODE",
		"MYCHEF_NEWSLETTER_PENDING_DAYS",
		"MYCHEF_NEWSLETTER_WITHDRAWN_DAYS",
		"MYCHEF_TRACE_DIR",
	} {
		t.Setenv(name, "")
	}
	return run()
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused migration left a database at %s: %v", filepath.Base(path), err)
	}
}

func readPairFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestMigrationAcquiresBothLocksBeforeOpeningPrimary(t *testing.T) {
	root := t.TempDir()
	primary, journal := filepath.Join(root, "app.sqlite"), filepath.Join(root, "journal.sqlite")
	unlock, err := store.LockApplication(journal)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := runPairUpgrade(t, primary, journal); err == nil {
		t.Fatal("migration acquired a journal already in use")
	}
	requireAbsent(t, primary)
	requireAbsent(t, journal)
}

func TestMigrationRefusesJournalFromAnotherPair(t *testing.T) {
	root := t.TempDir()
	original, journal := filepath.Join(root, "existing.sqlite"), filepath.Join(root, "journal.sqlite")
	if err := runPairUpgrade(t, original, journal); err != nil {
		t.Fatal(err)
	}
	initial := readPairFile(t, journal)
	primary := filepath.Join(root, "unrelated.sqlite")
	if err := runPairUpgrade(t, primary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
		t.Fatalf("migration returned %v for an unrelated pair", err)
	}
	requireAbsent(t, primary)
	if !bytes.Equal(initial, readPairFile(t, journal)) {
		t.Fatal("refusal changed the existing journal")
	}
}

func TestMigrationChecksExistingDeletionProofsBeforeOpeningPair(t *testing.T) {
	root := t.TempDir()
	primary, journal := filepath.Join(root, "app.sqlite"), filepath.Join(root, "journal.sqlite")
	if err := runPairUpgrade(t, primary, journal); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(primary, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.SQL.Exec("INSERT INTO lifecycle_operations(operation,incarnation,created_ns) VALUES(?,?,1)",
		strings.Repeat("a", 32), strings.Repeat("b", 32))
	closeErr := db.Close()
	if err := errors.Join(err, closeErr); err != nil {
		t.Fatal(err)
	}
	initialPrimary, initialJournal := readPairFile(t, primary), readPairFile(t, journal)
	if err := runPairUpgrade(t, primary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
		t.Fatalf("migration returned %v for a journal missing known lifecycle work", err)
	}
	if !bytes.Equal(initialPrimary, readPairFile(t, primary)) || !bytes.Equal(initialJournal, readPairFile(t, journal)) {
		t.Fatal("refusal changed the existing primary or journal")
	}
}

func TestMigrationPreflightsDeletionStorageWhenPrimaryHasNoDeletionProofs(t *testing.T) {
	for _, tc := range []struct {
		name, replacement string
	}{
		{name: "missing table"},
		{name: "incomplete table", replacement: "CREATE TABLE lifecycle_deletions(operation TEXT, incarnation TEXT, state TEXT) STRICT"},
		{name: "view in place of table", replacement: "CREATE VIEW lifecycle_deletions AS SELECT '' AS operation,'' AS incarnation,'' AS state,0 AS created_ns WHERE 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			primary, journal := filepath.Join(root, "app.sqlite"), filepath.Join(root, "journal.sqlite")
			if err := runPairUpgrade(t, primary, journal); err != nil {
				t.Fatal(err)
			}
			db, err := store.Open(journal, false)
			if err != nil {
				t.Fatal(err)
			}
			_, dropErr := db.SQL.Exec("DROP TABLE lifecycle_deletions")
			var replacementErr error
			if dropErr == nil && tc.replacement != "" {
				_, replacementErr = db.SQL.Exec(tc.replacement)
			}
			if err := errors.Join(dropErr, replacementErr, db.Close()); err != nil {
				t.Fatal(err)
			}
			initialPrimary, initialJournal := readPairFile(t, primary), readPairFile(t, journal)
			if err := checkUpgradePair(context.Background(), primary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
				t.Fatalf("read-only preflight returned %v for incomplete journal", err)
			}
			if err := runPairUpgrade(t, primary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
				t.Fatalf("upgrade returned %v for incomplete journal", err)
			}
			if !bytes.Equal(initialPrimary, readPairFile(t, primary)) || !bytes.Equal(initialJournal, readPairFile(t, journal)) {
				t.Fatal("refusal changed the existing primary or journal")
			}
		})
	}
}

func seedPrimaryInDeleteMode(t *testing.T, path, schema string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, seedErr := db.Exec("PRAGMA journal_mode=DELETE; " + schema)
	if err := errors.Join(seedErr, db.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationRefusesUnknownPrimaryBeforeChangingJournalMode(t *testing.T) {
	const metadata = "CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,checksum TEXT NOT NULL,dirty BOOLEAN NOT NULL); "
	firstChecksum := sha256.Sum256([]byte(migrations.Initial))
	for _, tc := range []struct {
		name, schema string
	}{
		{name: "unrelated", schema: "CREATE TABLE unrelated(note TEXT); INSERT INTO unrelated VALUES('fixture')"},
		{name: "unversioned view", schema: "CREATE VIEW unrelated AS SELECT 1"},
		{name: "unknown checksum", schema: metadata + "INSERT INTO schema_migrations VALUES(1,'unknown',0)"},
		{name: "dirty", schema: metadata + fmt.Sprintf("INSERT INTO schema_migrations VALUES(1,'%x',1)", firstChecksum)},
		{name: "empty metadata with unrelated objects", schema: metadata + "CREATE TABLE unrelated(note TEXT)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			primary, journal := filepath.Join(root, "app.sqlite"), filepath.Join(root, "journal.sqlite")
			seedPrimaryInDeleteMode(t, primary, tc.schema)
			initial := readPairFile(t, primary)
			err := runPairUpgrade(t, primary, journal)
			if !bytes.Equal(initial, readPairFile(t, primary)) {
				t.Errorf("refusal changed primary bytes (upgrade returned %v)", err)
			}
			if err == nil {
				t.Error("upgrade accepted an unrecognized primary")
			}
			requireAbsent(t, journal)
			requireAbsent(t, primary+"-wal")
			requireAbsent(t, primary+"-shm")
		})
	}
}

func TestMigrationAcceptsEmptyAndKnownLegacyPrimaryWithoutJournal(t *testing.T) {
	const metadata = "CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,checksum TEXT NOT NULL,dirty BOOLEAN NOT NULL); "
	for _, tc := range []struct {
		name, schema string
	}{
		{name: "empty file", schema: "VACUUM"},
		{name: "empty metadata", schema: metadata},
		{name: "legacy MyChef", schema: migrations.Initial + metadata +
			fmt.Sprintf("INSERT INTO schema_migrations VALUES(1,'%x',0)", sha256.Sum256([]byte(migrations.Initial)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			primary, journal := filepath.Join(root, "app.sqlite"), filepath.Join(root, "journal.sqlite")
			seedPrimaryInDeleteMode(t, primary, tc.schema)
			if err := runPairUpgrade(t, primary, journal); err != nil {
				t.Fatal(err)
			}
			if err := checkUpgradePair(t.Context(), primary, journal); err != nil {
				t.Fatal(err)
			}
		})
	}
}
