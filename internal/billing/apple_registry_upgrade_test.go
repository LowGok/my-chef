package billing

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAppleAttestRegistryRequiresExplicitBuildScopeMigration(t *testing.T) {
	db, j, now := fixture(t)
	ctx := t.Context()
	const family = "99998888777766665555444433332222"
	oldScope := sha256.Sum256([]byte("previous approved policy"))
	oldKey := sha256.Sum256([]byte("previous verified key"))
	var point [65]byte
	point[0] = 4

	if _, err := db.ExecContext(ctx, "DROP TABLE billing_apple_attested_keys"); err != nil {
		t.Fatal(err)
	}
	legacy := strings.Replace(appleAttestRegistrySchema,
		"PRIMARY KEY(incarnation,family,environment,scope)", "PRIMARY KEY(incarnation,family,environment)", 1)
	if _, err := db.ExecContext(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO billing_apple_attested_keys VALUES(?,?,?,?,?,?,?)",
		owner, family, Sandbox, oldScope[:], oldKey[:], point[:], 7); err != nil {
		t.Fatal(err)
	}
	attempt, err := j.ReserveNative(ctx, owner, family, Sandbox, Apple, Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	launch, err := j.LaunchForNativeCancellation(ctx, attempt, owner, family, oldKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if runtime, err := StartRuntime(ctx, db); runtime != nil || !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("new runtime started before the scoped enrollment migration: %v", err)
	}
	if err := j.CurrentRuntime(ctx); err != nil {
		t.Fatalf("refused startup invalidated the earlier runtime: %v", err)
	}
	if err := CheckStorage(ctx, db); err != nil {
		t.Fatalf("the existing account-deletion storage check changed: %v", err)
	}
	for range 2 {
		if err := Migrate(ctx, db); err != nil {
			t.Fatalf("the explicit migration was not repeatable: %v", err)
		}
	}
	var counter int
	if err := db.QueryRowContext(ctx, `SELECT counter FROM billing_apple_attested_keys
WHERE incarnation=? AND family=? AND environment=? AND scope=? AND key_id=?`,
		owner, family, Sandbox, oldScope[:], oldKey[:]).Scan(&counter); err != nil || counter != 7 {
		t.Fatalf("migration lost the original key or counter (%d): %v", counter, err)
	}
	if err := j.CurrentRuntime(ctx); err != nil {
		t.Fatalf("migration itself rotated the runtime: %v", err)
	}
	runtime, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.ReserveNative(ctx, owner, family, Sandbox, Apple, Annual, now.Add(ReservationLifetime+time.Minute)); !errors.Is(err, ErrCheckoutBusy) {
		t.Fatalf("upgrade and permit expiry allowed a second reservation while the earlier launch is unresolved: %v", err)
	}
	offer := Offer{Store: Apple, Environment: Sandbox, Product: "monthly", App: fixtureAppleApp, Interval: Monthly}
	period := VerifiedPeriod{Store: Apple, Environment: Sandbox, Binding: launch.Attempt.Binding, Subscription: "original-lineage",
		Transaction: "original-funded-transaction", Interval: Monthly, StartsAt: now, PaidThrough: now.Add(24 * time.Hour), ObservedAt: now.Add(time.Minute)}
	provider := fakeProvider{proof: ProviderProof{App: offer.App, Product: offer.Product, Region: "BEL", Period: period}}
	result, err := runtime.ReconcileCheckout(ctx, owner, attempt, offer, "signed-fixture-reference", provider)
	if err != nil || !result.CompleteStoreTransaction {
		t.Fatalf("the original attempt did not reconcile after migration: %v", err)
	}
	view, err := runtime.NativeOverview(ctx, owner, family, Sandbox, Apple, now.Add(time.Minute))
	if err != nil || view.Subscription == nil || !view.Subscription.PaidThrough.Equal(period.PaidThrough) {
		t.Fatalf("failed to preserve the original paid-through state: %v", err)
	}
}

func TestAppleAttestRegistryRollsBackInterruptedCopyAndRejectsUnknownShape(t *testing.T) {
	for _, tc := range []struct {
		name      string
		oldSchema string
		insert    string
	}{
		{
			name: "invalid legacy row fails copy without discarding it",
			oldSchema: strings.Replace(appleAttestRegistrySchema,
				"PRIMARY KEY(incarnation,family,environment,scope)", "PRIMARY KEY(incarnation,family,environment)", 1),
			insert: `PRAGMA ignore_check_constraints=ON;
INSERT INTO billing_apple_attested_keys VALUES('synthetic','test','sandbox',X'00',zeroblob(32),zeroblob(65),11);
PRAGMA ignore_check_constraints=OFF;`,
		},
		{
			name:      "missing global key identity constraint",
			oldSchema: strings.Replace(appleAttestRegistrySchema, "key_id BLOB NOT NULL UNIQUE", "key_id BLOB NOT NULL", 1),
			insert: `INSERT INTO billing_apple_attested_keys
VALUES('synthetic','test','sandbox',zeroblob(32),zeroblob(32),zeroblob(65),11);`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, j, _ := fixture(t)
			ctx := t.Context()
			if _, err := db.ExecContext(ctx, "DROP TABLE billing_apple_attested_keys;"+tc.oldSchema+tc.insert); err != nil {
				t.Fatal(err)
			}
			var before string
			if err := db.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name='billing_apple_attested_keys'").Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(ctx, db); err == nil {
				t.Fatal("an unsafe store was migrated")
			}
			var after string
			var counter, staged int
			if err := db.QueryRowContext(ctx, `SELECT
 (SELECT sql FROM sqlite_schema WHERE name='billing_apple_attested_keys'),
 (SELECT counter FROM billing_apple_attested_keys),
 (SELECT count(*) FROM sqlite_schema WHERE name='billing_apple_attested_keys_previous')`).Scan(&after, &counter, &staged); err != nil ||
				after != before || counter != 11 || staged != 0 {
				t.Fatalf("failed migration did not preserve the exact original table and row: %d, %d, %v", counter, staged, err)
			}
			if runtime, err := StartRuntime(ctx, db); runtime != nil || !errors.Is(err, ErrStoreUnavailable) {
				t.Fatalf("new runtime started on the unsafe shape: %v", err)
			}
			if err := j.CurrentRuntime(ctx); err != nil {
				t.Fatalf("failed migration or startup changed the runtime: %v", err)
			}
		})
	}
}

func TestAppleAttestRegistryRefusesConstraintDriftAndRelatedObjects(t *testing.T) {
	for _, tc := range []struct {
		name string
		ddl  string
	}{
		{
			name: "missing counter check",
			ddl: "DROP TABLE billing_apple_attested_keys;" +
				strings.Replace(appleAttestRegistrySchema, " CHECK(counter BETWEEN 0 AND 4294967295)", "", 1),
		},
		{
			name: "unexpected trigger attached to legacy table",
			ddl: "DROP TABLE billing_apple_attested_keys;" +
				strings.Replace(appleAttestRegistrySchema, "PRIMARY KEY(incarnation,family,environment,scope)", "PRIMARY KEY(incarnation,family,environment)", 1) +
				"CREATE TRIGGER attached AFTER INSERT ON billing_apple_attested_keys BEGIN SELECT 1; END;",
		},
		{
			name: "unknown table references enrolled keys",
			ddl:  "CREATE TABLE unexpected_child(id BLOB REFERENCES billing_apple_attested_keys(key_id));",
		},
		{
			name: "unknown view points at enrolled keys",
			ddl:  "CREATE VIEW unexpected_view AS SELECT counter FROM billing_apple_attested_keys;",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, j, _ := fixture(t)
			ctx := t.Context()
			if _, err := db.ExecContext(ctx, tc.ddl); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(ctx, db); !errors.Is(err, ErrStoreUnavailable) {
				t.Errorf("the migration accepted an unsupported layout: %v", err)
			}
			if runtime, err := StartRuntime(ctx, db); runtime != nil || !errors.Is(err, ErrStoreUnavailable) {
				t.Errorf("runtime started on an unsupported layout: %v", err)
			}
			if err := j.CurrentRuntime(ctx); err != nil {
				t.Fatal("a refused migration or startup changed the runtime", err)
			}
		})
	}
}
