package store

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/LowGok/my-chef/internal/billing"
)

func TestBillingJournalExplicitlyProvisionedAndBoundToApp(t *testing.T) {
	s, actor, _, _, now := personalFixture(t)
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "app.lifecycle")
	lifecycle, err := s.InitializeLifecycleJournal(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.Billing(ctx); err == nil {
		t.Fatal("billing started before explicit migration")
	}
	if err := MigratePremiumJournal(ctx, s.Path, path); err != nil {
		t.Fatal(err)
	}
	journal, err := lifecycle.Billing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	owner := entitlementIdentity(t, s, actor.UserID)
	attempt, err := journal.Reserve(ctx, owner, billing.Sandbox, billing.Apple, billing.Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.Close(); err != nil {
		t.Fatal(err)
	}
	lifecycle, err = s.OpenLifecycleJournal(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lifecycle.Close() }()
	journal, err = lifecycle.Billing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Launch(ctx, attempt, now); err != nil {
		t.Fatalf("checkout not durable across journal reopen: %v", err)
	}
	var tables int
	if err := s.SQL.QueryRow("SELECT count(*) FROM sqlite_master WHERE name LIKE 'billing_%'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("billing tables leaked into ordinary application snapshots: %d %v", tables, err)
	}
}

func TestBillingJournalSharesOneGenerationAcrossStartupPaths(t *testing.T) {
	app, lifecycle, _ := billingAccountDeletionFixture(t)
	ctx := t.Context()
	type started struct {
		runtime *billing.Journal
		err     error
	}
	results := make(chan started, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	start := make(chan struct{})
	go func() {
		ready.Done()
		<-start
		journal, err := lifecycle.Billing(ctx)
		results <- started{runtime: journal, err: err}
	}()
	go func() {
		ready.Done()
		<-start
		journal, err := lifecycle.StartPremiumRuntime(ctx, app)
		results <- started{runtime: journal, err: err}
	}()
	ready.Wait()
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.runtime == nil || first.runtime != second.runtime {
		t.Fatalf("the two callers did not share the runtime: %v, %v", first.err, second.err)
	}
	if err := first.runtime.CurrentRuntime(ctx); err != nil {
		t.Fatal("one caller retired the other's generation", err)
	}
}
