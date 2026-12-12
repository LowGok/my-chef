package store

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/LowGok/my-chef/migrations"
)

func TestFeedbackMigrationPreservesAppSchemaAndData(t *testing.T) {
	ctx := t.Context()
	source := versionFourEmailStore(t, "feedback-fixture@example.test")
	for _, step := range []func(context.Context) error{
		source.migrateEmailIdentity, source.migrateEmailLimits, source.migrateSignUp,
		source.migrateEmailVerification, source.migrateEmailChange, source.migratePasswordRecovery,
	} {
		if err := step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := source.SQL.ExecContext(ctx, `
INSERT INTO sessions(hash,user_id,expires_unix) VALUES('private-fixture',1,4102444800);
INSERT INTO menus(id,user_id,created_unix) VALUES(1,1,1234);
INSERT INTO meals(meal_id,creator_id,menu_id,creationdate,recipetitle)
VALUES(1,1,1,'2026-11-06','Original recipe');
INSERT INTO favorites(user_id,recipe_id,body,created_unix)
VALUES(1,1,'{"id":"1","title":"Original recipe"}',1234);
INSERT INTO shopping_lists(user_id,week,revision,body)
VALUES(1,'2026-11-02',3,'{"items":[]}');
`); err != nil {
		t.Fatal(err)
	}
	type snapshot struct {
		objects map[string]string
		rows    [6]string
	}
	read := func(db *Store) snapshot {
		t.Helper()
		out := snapshot{objects: map[string]string{}}
		rows, err := db.SQL.QueryContext(ctx, "SELECT name,sql FROM sqlite_schema WHERE type IN ('table','index') AND sql IS NOT NULL AND name NOT LIKE 'sqlite_%'")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name, sql string
			if err := rows.Scan(&name, &sql); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			out.objects[name] = sql
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		for i, query := range []string{
			"SELECT email||':'||password FROM users WHERE user_id=1",
			"SELECT user_id||':'||expires_unix FROM sessions WHERE hash='private-fixture'",
			"SELECT user_id||':'||created_unix FROM menus WHERE id=1",
			"SELECT creator_id||':'||menu_id||':'||creationdate||':'||recipetitle FROM meals WHERE meal_id=1",
			"SELECT recipe_id||':'||body FROM favorites WHERE user_id=1",
			"SELECT revision||':'||body FROM shopping_lists WHERE user_id=1",
		} {
			if err := db.SQL.QueryRowContext(ctx, query).Scan(&out.rows[i]); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	before := read(source)
	destination := filepath.Join(t.TempDir(), "feedback-restored.db")
	if err := source.publishSnapshot(ctx, destination, true); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(destination, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	if err := upgraded.CheckSchema(ctx); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := upgraded.SQL.QueryRowContext(ctx, "SELECT version FROM schema_migrations").Scan(&version); err != nil || version != len(schemaVersions) {
		t.Fatalf("expected current schema after feedback upgrade, got %d (%v)", version, err)
	}
	var stillPrivate bool
	if err := upgraded.SQL.QueryRowContext(ctx, "SELECT public_browser_revision IS NULL FROM sessions WHERE hash='private-fixture'").Scan(&stillPrivate); err != nil || !stillPrivate {
		t.Fatalf("migration changed existing private browser authority: %v", err)
	}
	after := read(upgraded)
	for name, definition := range before.objects {
		if name == "meals" {
			definition = strings.TrimSuffix(definition, ")") + ", personal_source TEXT CHECK(personal_source IS NULL OR json_valid(personal_source)))"
		}
		switch name {
		case "sessions", "signup_requests", "signup_proofs", "recovery_jobs", "recovery_proofs", "email_outbox":
			table, strict := strings.CutSuffix(definition, " STRICT")
			definition = strings.TrimSuffix(table, ")") + ", public_browser_revision INTEGER\n    CHECK(public_browser_revision IS NULL OR public_browser_revision > 0))"
			if strict {
				definition += " STRICT"
			}
		}
		if name == "recovery_account_orders" {
			definition = strings.TrimSuffix(definition, ") STRICT") + ", latest_public_browser_order INTEGER NOT NULL DEFAULT 0\n    CHECK(latest_public_browser_order >= 0)) STRICT"
		}
		if withoutLoginUsernameColumn(withoutNewsletterColumn(after.objects[name])) != definition {
			t.Fatalf("migration changed existing schema object %s", name)
		}
		delete(after.objects, name)
	}
	for _, name := range []string{"feedback_reports", "feedback_ratings", "feedback_rating_receipts", "feedback_reports_by_owner_time", "feedback_rating_receipts_by_owner_time", "account_incarnations", "lifecycle_binding", "lifecycle_operations", "account_mail_owners", "account_mail_owner", "account_signup_owners", "account_incarnation_pair", "personal_recipes", "personal_recipes_page", "personal_recipe_copy", "personal_recipe_versions", "personal_recipe_operations", "personal_recipe_operation_source", "personal_photo_assets", "personal_photo_attempts", "personal_photo_attempt_leases", "personal_photo_limits", "personal_photo_limit_key", "personal_photo_requests", "meals_personal_photo", "personal_recipe_queue", "personal_recipe_queue_pending", "personal_queue_receipts", "recipe_import_operations", "recipe_import_owner", "recipe_import_expiry", "personal_recipe_import_sources", "native_identity_policy", "native_families", "native_families_expiry", "native_accesses", "native_accesses_family", "native_refreshes", "native_refreshes_family", "entitlement_fixture", "entitlement_grants", "entitlement_grants_owner", "entitlement_fixture_operations", "entitlement_fixture_reserved", "entitlement_retired_leases", "analytics_preferences", "analytics_receipts", "analytics_outbox", "analytics_outbox_delivery", "analytics_signup", "analytics_generation", "analytics_installation", "analytics_gaps", "reminder_preferences", "reminder_preferences_due", "reminder_installations", "reminder_installations_owner", "reminder_occurrences", "reminder_occurrences_due", "reminder_dispatches", "reminder_dispatches_due"} {
		if after.objects[name] == "" {
			t.Fatalf("missing feature schema object %s", name)
		}
		delete(after.objects, name)
	}
	wantPlannerPermissions := migrationSchemaStatement(t, migrations.PublicPlannerAuthority, "CREATE TABLE planner_permissions (")
	if after.objects["planner_permissions"] != wantPlannerPermissions {
		t.Fatal("planner permission schema differs from migration 35")
	}
	delete(after.objects, "planner_permissions")
	for _, name := range []string{
		"reminder_installations_apple_callback", "reminder_installations_apple_unclassified",
		"reminder_apple_device_withdrawals", "reminder_apple_registration_permits", "reminder_apple_registration_expires",
		"reminder_dispatches_public_consent", "reminder_dispatches_pilot_consent",
		"reminder_apple_handoffs", "reminder_apple_handoffs_expiry", "reminder_apple_handoffs_destination",
		"reminder_apple_handoff_outcomes", "reminder_apple_handoff_receipts", "reminder_apple_handoff_receipts_expiry",
		"reminder_apple_handoff_receipts_destination", "reminder_apple_bootstraps", "reminder_apple_bootstraps_expiry",
		"reminder_apple_attest_keys", "reminder_apple_attest_keys_incarnation",
	} {
		if after.objects[name] == "" {
			t.Fatalf("missing public notification schema object %s", name)
		}
		delete(after.objects, name)
	}
	if after.objects["public_native_identity_policy"] == "" {
		t.Fatal("missing public native identity policy schema")
	}
	delete(after.objects, "public_native_identity_policy")
	for _, name := range []string{"users_app_login_username_key", "newsletter_sequence", "newsletter_requests", "newsletter_subscriptions", "newsletter_proofs", "newsletter_proof_user", "newsletter_erasures", "newsletter_identity_namespace", "newsletter_identity_matches", "account_incarnation_identity_owner", "newsletter_identity_commits", "newsletter_identity_creations"} {
		if after.objects[name] == "" {
			t.Fatalf("missing newsletter schema object %s", name)
		}
		delete(after.objects, name)
	}
	for name := range after.objects {
		t.Errorf("unexpected schema object %s", name)
	}
	if after.rows != before.rows || !reflect.DeepEqual(read(source), before) {
		t.Fatal("migration changed representative data or the v10 snapshot")
	}
}

func migrationSchemaStatement(t *testing.T, migration, prefix string) string {
	t.Helper()
	_, tail, found := strings.Cut(migration, prefix)
	statement, _, terminated := strings.Cut(tail, ";")
	if !found || !terminated {
		t.Fatalf("migration is missing schema statement %q", prefix)
	}
	return prefix + statement
}
