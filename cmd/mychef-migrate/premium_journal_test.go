package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

func runPremiumJournalUpgrade(primary, journal string) error {
	args := os.Args
	defer func() { os.Args = args }()
	os.Args = []string{"mychef-migrate", "premium-journal-up", "--db", primary, "--lifecycle-db", journal}
	return run()
}

func TestPremiumJournalUpgradeRequiresExplicitBoundPair(t *testing.T) {
	root := t.TempDir()
	primary, journal := filepath.Join(root, "app.db"), filepath.Join(root, "app.lifecycle")
	if err := runPairUpgrade(t, primary, journal); err != nil {
		t.Fatal(err)
	}
	originalPrimary := readPairFile(t, primary)
	originalJournal := readPairFile(t, journal)
	otherPrimary, otherJournal := filepath.Join(root, "other.db"), filepath.Join(root, "other.lifecycle")
	if err := runPairUpgrade(t, otherPrimary, otherJournal); err != nil {
		t.Fatal(err)
	}
	if err := runPremiumJournalUpgrade(otherPrimary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
		t.Fatalf("explicit upgrade did not refuse another pair: %v", err)
	}
	if !bytes.Equal(originalJournal, readPairFile(t, journal)) {
		t.Fatal("wrong-pair refusal changed the journal")
	}
	unlock, err := store.LockApplication(journal)
	if err != nil {
		t.Fatal(err)
	}
	lockedErr := runPremiumJournalUpgrade(primary, journal)
	unlock()
	if lockedErr == nil || !bytes.Equal(originalJournal, readPairFile(t, journal)) {
		t.Fatalf("explicit upgrade wrote a journal held by another writer: %v", lockedErr)
	}
	var firstKey []byte
	for attempt := range 2 {
		if err := runPremiumJournalUpgrade(primary, journal); err != nil {
			t.Fatalf("explicit upgrade %d returned %v", attempt, err)
		}
		func() {
			probe, err := store.OpenReadOnly(journal)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = probe.Close() }()
			if err := billing.CheckRuntimeStorage(t.Context(), probe.SQL); err != nil {
				t.Fatalf("migration left unusable billing storage: %v", err)
			}
			var key []byte
			var runtimeRows int
			if err := probe.SQL.QueryRow("SELECT key,(SELECT count(*) FROM billing_runtime) FROM billing_privacy_key").Scan(&key, &runtimeRows); err != nil || runtimeRows != 0 {
				t.Fatalf("schema migration started a billing runtime: rows=%d err=%v", runtimeRows, err)
			}
			if attempt == 0 {
				firstKey = key
			} else if !bytes.Equal(firstKey, key) {
				t.Fatal("repeat migration replaced the protected journal key")
			}
		}()
	}
	if !bytes.Equal(originalPrimary, readPairFile(t, primary)) {
		t.Fatal("explicit journal migration wrote the primary database")
	}
}

func TestPremiumJournalUpgradeRollsBackIncompleteStorage(t *testing.T) {
	root := t.TempDir()
	primary, journal := filepath.Join(root, "app.db"), filepath.Join(root, "app.lifecycle")
	if err := runPairUpgrade(t, primary, journal); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(journal, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := billing.Migrate(t.Context(), db.SQL); err != nil {
		t.Fatal(err)
	}
	_, shapeErr := db.SQL.Exec("ALTER TABLE billing_play_polls RENAME COLUMN lease_ns TO previous_lease_ns; DROP TABLE billing_play_signups")
	if err := errors.Join(shapeErr, db.Close()); err != nil {
		t.Fatal(err)
	}
	if err := runPremiumJournalUpgrade(primary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
		t.Fatalf("explicit upgrade accepted a malformed journal: %v", err)
	}
	probe, err := store.OpenReadOnly(journal)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()
	var published bool
	if err := probe.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='billing_play_signups')").Scan(&published); err != nil || published {
		t.Fatalf("refused migration committed a partial schema upgrade: %v", err)
	}
}

func TestPremiumJournalUpgradeRefusesAliasedDatabaseFiles(t *testing.T) {
	root := t.TempDir()
	primary, journal := filepath.Join(root, "app.db"), filepath.Join(root, "app.lifecycle")
	if err := runPairUpgrade(t, primary, journal); err != nil {
		t.Fatal(err)
	}
	aliasPrimary, aliasJournal := filepath.Join(root, "app-alias.db"), filepath.Join(root, "journal-alias.db")
	if err := os.Symlink(primary, aliasPrimary); err != nil {
		t.Fatal(err)
	}
	originalPrimary, originalJournal := readPairFile(t, primary), readPairFile(t, journal)
	if err := runPremiumJournalUpgrade(aliasPrimary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
		t.Errorf("explicit migration accepted a symlink primary: %v", err)
	}
	if err := os.Link(journal, aliasJournal); err != nil {
		t.Fatal(err)
	}
	unlock, err := store.LockApplication(journal)
	if err != nil {
		t.Fatal(err)
	}
	aliasedErr := runPremiumJournalUpgrade(primary, aliasJournal)
	unlock()
	if !errors.Is(aliasedErr, store.ErrLifecycleJournal) {
		t.Errorf("explicit migration accepted a hard-linked journal: %v", aliasedErr)
	}
	if !bytes.Equal(originalPrimary, readPairFile(t, primary)) || !bytes.Equal(originalJournal, readPairFile(t, journal)) {
		t.Error("refusing an aliased pair changed the original files")
	}
}
