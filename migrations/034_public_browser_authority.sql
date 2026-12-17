ALTER TABLE sessions ADD COLUMN public_browser_revision INTEGER
    CHECK(public_browser_revision IS NULL OR public_browser_revision > 0);
ALTER TABLE signup_requests ADD COLUMN public_browser_revision INTEGER
    CHECK(public_browser_revision IS NULL OR public_browser_revision > 0);
ALTER TABLE signup_proofs ADD COLUMN public_browser_revision INTEGER
    CHECK(public_browser_revision IS NULL OR public_browser_revision > 0);
ALTER TABLE recovery_jobs ADD COLUMN public_browser_revision INTEGER
    CHECK(public_browser_revision IS NULL OR public_browser_revision > 0);
ALTER TABLE recovery_proofs ADD COLUMN public_browser_revision INTEGER
    CHECK(public_browser_revision IS NULL OR public_browser_revision > 0);
ALTER TABLE recovery_account_orders ADD COLUMN latest_public_browser_order INTEGER NOT NULL DEFAULT 0
    CHECK(latest_public_browser_order >= 0);
ALTER TABLE email_outbox ADD COLUMN public_browser_revision INTEGER
    CHECK(public_browser_revision IS NULL OR public_browser_revision > 0);
