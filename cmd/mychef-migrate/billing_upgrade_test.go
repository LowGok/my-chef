package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

func TestExistingIncompleteBillingPairBlocksOrdinaryUpgrade(t *testing.T) {
	root := t.TempDir()
	primary, journal := filepath.Join(root, "app.sqlite"), filepath.Join(root, "journal.sqlite")
	if err := runPairUpgrade(t, primary, journal); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(journal, false)
	if err != nil {
		t.Fatal(err)
	}
	migrationErr := billing.Migrate(t.Context(), db.SQL)
	var driftErr error
	if migrationErr == nil {
		_, driftErr = db.SQL.Exec("ALTER TABLE billing_play_polls RENAME COLUMN lease_ns TO previous_lease_ns")
	}
	if err := errors.Join(migrationErr, driftErr, db.Close()); err != nil {
		t.Fatal(err)
	}
	initialPrimary, initialJournal := readPairFile(t, primary), readPairFile(t, journal)
	if err := checkUpgradePair(t.Context(), primary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
		t.Errorf("read-only upgrade preflight accepted a journal the billing runtime cannot rotate: %v", err)
	}
	if err := runPairUpgrade(t, primary, journal); !errors.Is(err, store.ErrLifecycleJournal) {
		t.Errorf("ordinary upgrade accepted a journal the billing runtime cannot rotate: %v", err)
	}
	if !bytes.Equal(initialPrimary, readPairFile(t, primary)) || !bytes.Equal(initialJournal, readPairFile(t, journal)) {
		t.Error("refused upgrade changed the existing primary or journal")
	}
	db, err = store.Open(journal, false)
	if err != nil {
		t.Fatal(err)
	}
	_, repairErr := db.SQL.Exec("ALTER TABLE billing_play_polls RENAME COLUMN previous_lease_ns TO lease_ns")
	if err := errors.Join(repairErr, db.Close()); err != nil {
		t.Fatal(err)
	}
	if err := runPairUpgrade(t, primary, journal); err != nil {
		t.Fatalf("ordinary upgrade refused the compatible repaired pair: %v", err)
	}
}
