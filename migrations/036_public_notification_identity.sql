CREATE TABLE reminder_preferences_scoped (
    incarnation TEXT NOT NULL REFERENCES account_incarnations(incarnation) ON DELETE CASCADE,
    public_app INTEGER NOT NULL DEFAULT 0 CHECK(public_app IN (0,1)),
    zone TEXT NOT NULL CHECK(length(zone) BETWEEN 1 AND 100),
    current_enabled INTEGER NOT NULL CHECK(current_enabled IN (0,1)),
    advance_enabled INTEGER NOT NULL CHECK(advance_enabled IN (0,1)),
    advance_day INTEGER NOT NULL CHECK(advance_day BETWEEN 0 AND 6),
    advance_minute INTEGER NOT NULL CHECK(advance_minute BETWEEN 0 AND 1439),
    revision INTEGER NOT NULL CHECK(revision>0),
    apple_withdrawal_revision INTEGER NOT NULL DEFAULT 0 CHECK(apple_withdrawal_revision>=0),
    next_evaluation INTEGER NOT NULL,
    PRIMARY KEY(incarnation,public_app)
) STRICT;
CREATE TABLE reminder_installations_public (
    family_id TEXT PRIMARY KEY REFERENCES native_families(id) ON DELETE CASCADE,
    incarnation TEXT NOT NULL REFERENCES account_incarnations(incarnation) ON DELETE CASCADE,
    platform TEXT NOT NULL CHECK(platform IN ('ios','android')),
    provider TEXT NOT NULL CHECK(provider IN ('apns','fcm')),
    token_tag BLOB NOT NULL UNIQUE CHECK(length(token_tag)=32),
    token_cipher BLOB NOT NULL CHECK(length(token_cipher)>28),
    apple_callback_tag BLOB CHECK(apple_callback_tag IS NULL OR (provider='apns' AND length(apple_callback_tag)=32)),
    apple_handoff_attempt TEXT CHECK(apple_handoff_attempt IS NULL OR (provider='apns' AND length(apple_handoff_attempt)=32)),
    refreshed_unix INTEGER NOT NULL,
    identity_lane TEXT NOT NULL DEFAULT 'preview' CHECK(identity_lane IN ('preview','app','public-app')),
    environment TEXT NOT NULL DEFAULT 'production' CHECK(environment IN ('production','development')),
    identity_revision INTEGER NOT NULL DEFAULT 0 CHECK(identity_revision>=0),
    CHECK(identity_lane<>'public-app' OR (environment='production' AND identity_revision>0))
) STRICT;

INSERT INTO reminder_installations_public
    (family_id,incarnation,platform,provider,token_tag,token_cipher,refreshed_unix,identity_lane,environment,identity_revision)
SELECT family_id,incarnation,platform,provider,token_tag,token_cipher,refreshed_unix,identity_lane,environment,identity_revision
FROM reminder_installations;
DROP TABLE reminder_installations;
ALTER TABLE reminder_installations_public RENAME TO reminder_installations;
CREATE INDEX reminder_installations_owner ON reminder_installations(incarnation,family_id);

-- A server-keyed tag allows a complete equality check before a native client
-- sends a fresh APNs callback. Legacy rows remain safely unclassified.
CREATE UNIQUE INDEX reminder_installations_apple_callback ON reminder_installations(apple_callback_tag)
    WHERE apple_callback_tag IS NOT NULL;
CREATE INDEX reminder_installations_apple_unclassified ON reminder_installations(family_id)
    WHERE provider='apns' AND apple_callback_tag IS NULL;

-- If a compatible earlier writer replaces a callback without maintaining
-- the side index, mark it unclassified rather than using a stale match.
CREATE TRIGGER reminder_installations_apple_tag_invalidated
AFTER UPDATE OF token_tag ON reminder_installations
WHEN NEW.provider='apns' AND NEW.token_tag<>OLD.token_tag
  AND NEW.apple_callback_tag IS NOT NULL AND NEW.apple_callback_tag=OLD.apple_callback_tag
BEGIN UPDATE reminder_installations SET apple_callback_tag=NULL WHERE family_id=NEW.family_id; END;

CREATE TRIGGER reminder_installations_apple_attempt_invalidated
AFTER UPDATE OF token_tag,token_cipher ON reminder_installations
WHEN NEW.apple_handoff_attempt IS NOT NULL
  AND (NEW.token_tag<>OLD.token_tag OR NEW.token_cipher<>OLD.token_cipher)
BEGIN UPDATE reminder_installations SET apple_handoff_attempt=NULL WHERE family_id=NEW.family_id; END;

CREATE TABLE reminder_apple_device_withdrawals (
    family_id TEXT PRIMARY KEY REFERENCES native_families(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK(revision>0)
) STRICT;

CREATE TABLE reminder_apple_registration_permits (
    family_id TEXT PRIMARY KEY REFERENCES native_families(id) ON DELETE CASCADE,
    incarnation TEXT NOT NULL REFERENCES account_incarnations(incarnation) ON DELETE CASCADE,
    lane TEXT NOT NULL CHECK(lane IN ('app','public-app')),
    revision INTEGER NOT NULL CHECK(revision>0),
    preference_revision INTEGER NOT NULL CHECK(preference_revision>0),
    device_revision INTEGER NOT NULL CHECK(device_revision>=0),
    callback_tag BLOB NOT NULL UNIQUE CHECK(length(callback_tag)=32),
    device BLOB NOT NULL CHECK(length(device)=32),
    build BLOB NOT NULL CHECK(length(build)=32),
    permit_hash BLOB NOT NULL UNIQUE CHECK(length(permit_hash)=32),
    expires_unix INTEGER NOT NULL CHECK(expires_unix>0)
) STRICT;
CREATE INDEX reminder_apple_registration_expires ON reminder_apple_registration_permits(expires_unix);

CREATE TRIGGER reminder_installation_identity_insert BEFORE INSERT ON reminder_installations
WHEN NOT EXISTS(SELECT 1 FROM native_families f WHERE f.id=NEW.family_id AND f.identity_lane=NEW.identity_lane AND f.identity_revision=NEW.identity_revision)
BEGIN SELECT RAISE(ABORT,'reminder family identity mismatch'); END;

CREATE TRIGGER reminder_public_installation_authority BEFORE INSERT ON reminder_installations
WHEN NEW.identity_lane='public-app' AND NOT EXISTS(
    SELECT 1 FROM native_families f
    JOIN sessions s ON s.hash=f.anchor_hash
    JOIN account_incarnations a ON a.user_id=s.user_id AND a.incarnation=NEW.incarnation
    JOIN public_native_identity_policy p ON p.id=1 AND p.active=1 AND p.revision=f.identity_revision
    WHERE f.id=NEW.family_id AND f.identity_revision=NEW.identity_revision AND f.platform=NEW.platform
)
BEGIN SELECT RAISE(ABORT,'reminder public installation authority unavailable'); END;

CREATE TRIGGER reminder_installation_identity_update BEFORE UPDATE OF identity_lane,environment,identity_revision ON reminder_installations
WHEN NEW.identity_lane<>OLD.identity_lane OR NEW.environment<>OLD.environment OR NEW.identity_revision<>OLD.identity_revision
BEGIN SELECT RAISE(ABORT,'reminder installation identity is immutable'); END;

CREATE TRIGGER reminder_public_installation_binding_immutable BEFORE UPDATE OF family_id,incarnation,platform,provider ON reminder_installations
WHEN (OLD.identity_lane='public-app' OR EXISTS(
    SELECT 1 FROM native_families f WHERE f.id=NEW.family_id AND f.identity_lane='public-app'))
  AND (NEW.family_id<>OLD.family_id OR NEW.incarnation<>OLD.incarnation OR NEW.platform<>OLD.platform OR NEW.provider<>OLD.provider)
BEGIN SELECT RAISE(ABORT,'reminder public installation binding is immutable'); END;

CREATE TABLE reminder_occurrences_scoped (
    id TEXT PRIMARY KEY CHECK(length(id)=32),
    incarnation TEXT NOT NULL,
    public_app INTEGER NOT NULL DEFAULT 0 CHECK(public_app IN (0,1)),
    purpose TEXT NOT NULL CHECK(purpose IN ('current','advance')),
    target_week TEXT NOT NULL CHECK(length(target_week)=10),
    scheduled INTEGER NOT NULL,
    deadline INTEGER NOT NULL CHECK(deadline>scheduled),
    revision INTEGER NOT NULL,
    frozen INTEGER NOT NULL DEFAULT 0 CHECK(frozen IN (0,1)),
    next_check INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY(incarnation,public_app) REFERENCES reminder_preferences_scoped(incarnation,public_app) ON DELETE CASCADE,
    UNIQUE(incarnation,public_app,purpose,target_week)
) STRICT;

INSERT INTO reminder_preferences_scoped
    (incarnation,zone,current_enabled,advance_enabled,advance_day,advance_minute,revision,next_evaluation)
SELECT incarnation,zone,current_enabled,advance_enabled,advance_day,advance_minute,revision,next_evaluation
FROM reminder_preferences;

INSERT INTO reminder_occurrences_scoped
    (id,incarnation,purpose,target_week,scheduled,deadline,revision,frozen,next_check)
SELECT id,incarnation,purpose,target_week,scheduled,deadline,revision,frozen,next_check
FROM reminder_occurrences;

CREATE TABLE reminder_dispatches_public (
    reference TEXT PRIMARY KEY CHECK(length(reference)=32),
    occurrence TEXT NOT NULL REFERENCES reminder_occurrences_scoped(id) ON DELETE CASCADE,
    family_id TEXT NOT NULL CHECK(length(family_id)=32),
    state TEXT NOT NULL CHECK(state IN ('pending','sending','accepted','uncertain','permanent','suppressed')),
    next_attempt INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 5),
    submission_deadline INTEGER CHECK(submission_deadline IS NULL OR submission_deadline>0),
    schedule_checked INTEGER NOT NULL DEFAULT 0 CHECK(schedule_checked>=0),
    consent_revoked INTEGER NOT NULL DEFAULT 0 CHECK(consent_revoked IN (0,1)),
    identity_lane TEXT NOT NULL DEFAULT 'preview' CHECK(identity_lane IN ('preview','app','public-app')),
    environment TEXT NOT NULL DEFAULT 'production' CHECK(environment IN ('production','development')),
    identity_revision INTEGER NOT NULL DEFAULT 0 CHECK(identity_revision>=0),
    CHECK(identity_lane<>'public-app' OR (environment='production' AND identity_revision>0)),
    UNIQUE(occurrence,family_id)
) STRICT;

INSERT INTO reminder_dispatches_public
    (reference,occurrence,family_id,state,next_attempt,attempts,submission_deadline,schedule_checked,identity_lane,environment,identity_revision)
SELECT reference,occurrence,family_id,state,next_attempt,attempts,submission_deadline,schedule_checked,identity_lane,environment,identity_revision
FROM reminder_dispatches;
DROP TABLE reminder_dispatches;
DROP TABLE reminder_occurrences;
DROP TABLE reminder_preferences;
ALTER TABLE reminder_preferences_scoped RENAME TO reminder_preferences;
ALTER TABLE reminder_occurrences_scoped RENAME TO reminder_occurrences;
CREATE INDEX reminder_preferences_due ON reminder_preferences(next_evaluation,incarnation,public_app)
    WHERE current_enabled=1 OR advance_enabled=1;
CREATE INDEX reminder_occurrences_due ON reminder_occurrences(next_check,scheduled,id) WHERE frozen=0;
ALTER TABLE reminder_dispatches_public RENAME TO reminder_dispatches;
CREATE INDEX reminder_dispatches_due ON reminder_dispatches(next_attempt,reference) WHERE state='pending';
CREATE INDEX reminder_dispatches_public_consent ON reminder_dispatches(family_id)
    WHERE identity_lane='public-app' AND consent_revoked=0;

CREATE TRIGGER reminder_dispatch_scope BEFORE INSERT ON reminder_dispatches
WHEN NOT EXISTS (
    SELECT 1 FROM reminder_occurrences o WHERE o.id=NEW.occurrence AND o.public_app=(NEW.identity_lane='public-app')
)
BEGIN SELECT RAISE(ABORT,'reminder dispatch scope mismatch'); END;

CREATE TRIGGER reminder_dispatch_scope_update BEFORE UPDATE OF occurrence ON reminder_dispatches
WHEN NOT EXISTS (
    SELECT 1 FROM reminder_occurrences o WHERE o.id=NEW.occurrence AND o.public_app=(NEW.identity_lane='public-app')
)
BEGIN SELECT RAISE(ABORT,'reminder dispatch scope mismatch'); END;

CREATE TRIGGER reminder_occurrence_scope_immutable BEFORE UPDATE OF public_app ON reminder_occurrences
WHEN NEW.public_app<>OLD.public_app
BEGIN SELECT RAISE(ABORT,'reminder occurrence scope is immutable'); END;

CREATE TRIGGER reminder_public_dispatch_authority BEFORE INSERT ON reminder_dispatches
WHEN (NEW.identity_lane='public-app' OR EXISTS(
    SELECT 1 FROM native_families f WHERE f.id=NEW.family_id AND f.identity_lane='public-app'))
  AND NOT EXISTS(
    SELECT 1 FROM reminder_installations i
    JOIN native_families f ON f.id=i.family_id AND f.identity_lane=i.identity_lane AND f.identity_revision=i.identity_revision
    JOIN reminder_occurrences o ON o.id=NEW.occurrence AND o.incarnation=i.incarnation
    JOIN public_native_identity_policy p ON p.id=1 AND p.active=1 AND p.revision=i.identity_revision
    WHERE i.family_id=NEW.family_id AND i.identity_lane='public-app' AND i.identity_lane=NEW.identity_lane
      AND i.environment=NEW.environment AND i.identity_revision=NEW.identity_revision
)
BEGIN SELECT RAISE(ABORT,'reminder public dispatch authority unavailable'); END;

CREATE TRIGGER reminder_dispatch_identity_update BEFORE UPDATE OF identity_lane,environment,identity_revision ON reminder_dispatches
WHEN NEW.identity_lane<>OLD.identity_lane OR NEW.environment<>OLD.environment OR NEW.identity_revision<>OLD.identity_revision
BEGIN SELECT RAISE(ABORT,'reminder dispatch identity is immutable'); END;

CREATE TRIGGER reminder_public_dispatch_binding_immutable BEFORE UPDATE OF family_id,occurrence ON reminder_dispatches
WHEN (OLD.identity_lane='public-app' OR EXISTS(
    SELECT 1 FROM native_families f WHERE f.id=NEW.family_id AND f.identity_lane='public-app'))
  AND (NEW.family_id<>OLD.family_id OR NEW.occurrence<>OLD.occurrence)
BEGIN SELECT RAISE(ABORT,'reminder public dispatch binding is immutable'); END;

-- A claimed send may already have crossed the in-process provider gate.
-- Preserve its eventual receipt but never revive it or allow a retry.
CREATE TRIGGER reminder_public_consent_removed AFTER DELETE ON reminder_installations
WHEN OLD.identity_lane='public-app'
BEGIN
    UPDATE reminder_dispatches SET consent_revoked=1,
        state=CASE WHEN state='pending' THEN 'suppressed' ELSE state END
    WHERE family_id=OLD.family_id AND identity_lane='public-app' AND consent_revoked=0 AND state IN ('pending','sending','accepted','uncertain');
END;

CREATE TRIGGER reminder_public_consent_replaced AFTER UPDATE OF token_tag ON reminder_installations
WHEN OLD.identity_lane='public-app' AND NEW.token_tag<>OLD.token_tag
BEGIN
    UPDATE reminder_dispatches SET consent_revoked=1,
        state=CASE WHEN state='pending' THEN 'suppressed' ELSE state END
    WHERE family_id=OLD.family_id AND identity_lane='public-app' AND consent_revoked=0 AND state IN ('pending','sending','accepted','uncertain');
END;

-- Schema 35 recorded completed outcomes but did not record retirement.
-- Preserve matched active installations. A handoff must retire its exact
-- source on this schema, since old same-family re-enrollment is ambiguous.
UPDATE reminder_dispatches AS d
SET consent_revoked=1, state=CASE WHEN state='pending' THEN 'suppressed' ELSE state END
WHERE d.identity_lane='app' AND d.environment='production'
  AND d.state IN ('pending','sending','accepted','uncertain')
  AND EXISTS(SELECT 1 FROM native_families f WHERE f.id=d.family_id AND f.platform='ios')
  AND NOT EXISTS(
      SELECT 1 FROM reminder_installations i
      JOIN reminder_occurrences o ON o.id=d.occurrence AND o.incarnation=i.incarnation
      JOIN native_families f ON f.id=i.family_id AND f.identity_lane=i.identity_lane
          AND f.identity_revision=i.identity_revision AND f.platform=i.platform
      WHERE i.family_id=d.family_id AND i.provider='apns'
        AND i.identity_lane=d.identity_lane AND i.identity_revision=d.identity_revision
        AND i.environment=d.environment
  );

-- Retiring the production Pilot APNs registration also fences existing sends.
-- This is needed even if Apple returns the same token when the app registers again.
CREATE INDEX reminder_dispatches_pilot_consent ON reminder_dispatches(family_id)
    WHERE identity_lane='app' AND environment='production' AND consent_revoked=0;

CREATE TRIGGER reminder_pilot_apns_consent_removed AFTER DELETE ON reminder_installations
WHEN OLD.identity_lane='app' AND OLD.environment='production' AND OLD.provider='apns'
BEGIN
    UPDATE reminder_dispatches SET consent_revoked=1,
        state=CASE WHEN state='pending' THEN 'suppressed' ELSE state END
    WHERE family_id=OLD.family_id AND identity_lane='app' AND environment='production'
      AND identity_revision=OLD.identity_revision AND consent_revoked=0
      AND state IN ('pending','sending','accepted','uncertain');
END;

CREATE TRIGGER reminder_pilot_apns_consent_replaced AFTER UPDATE OF token_tag ON reminder_installations
WHEN OLD.identity_lane='app' AND OLD.environment='production' AND OLD.provider='apns'
  AND NEW.token_tag<>OLD.token_tag
BEGIN
    UPDATE reminder_dispatches SET consent_revoked=1,
        state=CASE WHEN state='pending' THEN 'suppressed' ELSE state END
    WHERE family_id=OLD.family_id AND identity_lane='app' AND environment='production'
      AND identity_revision=OLD.identity_revision AND consent_revoked=0
      AND state IN ('pending','sending','accepted','uncertain');
END;

CREATE TRIGGER reminder_apple_preference_withdrawal AFTER UPDATE OF current_enabled,advance_enabled ON reminder_preferences
WHEN (OLD.current_enabled=1 AND NEW.current_enabled=0) OR (OLD.advance_enabled=1 AND NEW.advance_enabled=0)
BEGIN
    UPDATE reminder_preferences SET apple_withdrawal_revision=apple_withdrawal_revision+1
    WHERE incarnation=NEW.incarnation AND public_app=NEW.public_app;
END;

CREATE TRIGGER reminder_public_preference_disabled AFTER UPDATE OF current_enabled,advance_enabled ON reminder_preferences
WHEN NEW.public_app=1 AND ((OLD.current_enabled=1 AND NEW.current_enabled=0) OR (OLD.advance_enabled=1 AND NEW.advance_enabled=0))
BEGIN
    UPDATE reminder_dispatches SET consent_revoked=1,
        state=CASE WHEN state='pending' THEN 'suppressed' ELSE state END
    WHERE identity_lane='public-app' AND consent_revoked=0 AND state IN ('pending','sending','accepted','uncertain')
      AND occurrence IN (SELECT id FROM reminder_occurrences WHERE incarnation=NEW.incarnation AND public_app=1 AND (
          (purpose='current' AND NEW.current_enabled=0) OR (purpose='advance' AND NEW.advance_enabled=0)));
END;

CREATE TABLE reminder_apple_handoffs (
    source_family TEXT PRIMARY KEY NOT NULL REFERENCES native_families(id) ON DELETE CASCADE,
    source_lane TEXT NOT NULL CHECK(source_lane IN ('app','public-app')),
    source_revision INTEGER NOT NULL CHECK(source_revision>0),
    incarnation TEXT NOT NULL REFERENCES account_incarnations(incarnation) ON DELETE CASCADE,
    source_seal BLOB NOT NULL CHECK(length(source_seal)=32),
    device BLOB NOT NULL CHECK(length(device)=32),
    ticket_hash BLOB UNIQUE NOT NULL CHECK(length(ticket_hash)=32),
    expires_unix INTEGER NOT NULL,
    source_preference_withdrawal INTEGER NOT NULL CHECK(source_preference_withdrawal>=0),
    source_device_withdrawal INTEGER NOT NULL CHECK(source_device_withdrawal>=0),
    attempt TEXT UNIQUE,
    challenge BLOB CHECK(challenge IS NULL OR length(challenge)=32),
    destination_family TEXT REFERENCES native_families(id) ON DELETE CASCADE,
    destination_revision INTEGER CHECK(destination_revision>0),
    destination_build BLOB CHECK(destination_build IS NULL OR length(destination_build)=32),
    CHECK((attempt IS NULL AND challenge IS NULL AND destination_family IS NULL
           AND destination_revision IS NULL AND destination_build IS NULL)
       OR (attempt IS NOT NULL AND length(attempt)=32 AND challenge IS NOT NULL
           AND destination_family IS NOT NULL AND destination_family<>source_family
           AND destination_revision IS NOT NULL AND destination_build IS NOT NULL))
) STRICT;
CREATE INDEX reminder_apple_handoffs_expiry ON reminder_apple_handoffs(expires_unix);
CREATE INDEX reminder_apple_handoffs_destination ON reminder_apple_handoffs(destination_family);

-- A single current outcome follows the destination family. It distinguishes
-- an abandoned attempt from a commit even if the source is revoked or the
-- destination enrollment has been withdrawn.
CREATE TABLE reminder_apple_handoff_outcomes (
    destination_family TEXT PRIMARY KEY NOT NULL REFERENCES native_families(id) ON DELETE CASCADE,
    attempt TEXT UNIQUE NOT NULL CHECK(length(attempt)=32),
    origin BLOB NOT NULL CHECK(length(origin)=32),
    alternate_origin BLOB CHECK(alternate_origin IS NULL OR length(alternate_origin)=32),
    state TEXT NOT NULL CHECK(state IN ('pending','committed','cancelled'))
) STRICT;


-- Completion outlives revocation of the previous native session. Both the
-- active enrollment and the recovery receipt belong to the destination.
CREATE TABLE reminder_apple_handoff_receipts (
    attempt TEXT PRIMARY KEY NOT NULL CHECK(length(attempt)=32),
    destination_family TEXT NOT NULL REFERENCES native_families(id) ON DELETE CASCADE,
    destination_revision INTEGER NOT NULL CHECK(destination_revision>0),
    incarnation TEXT NOT NULL REFERENCES account_incarnations(incarnation) ON DELETE CASCADE,
    device BLOB NOT NULL CHECK(length(device)=32),
    destination_build BLOB NOT NULL CHECK(length(destination_build)=32),
    destination_seal BLOB NOT NULL CHECK(length(destination_seal)=32),
    expires_unix INTEGER NOT NULL
) STRICT;
CREATE INDEX reminder_apple_handoff_receipts_expiry ON reminder_apple_handoff_receipts(expires_unix);
CREATE INDEX reminder_apple_handoff_receipts_destination ON reminder_apple_handoff_receipts(destination_family);

CREATE TABLE reminder_apple_bootstraps (
    family_id TEXT NOT NULL REFERENCES native_families(id) ON DELETE CASCADE,
    operation TEXT NOT NULL CHECK(operation IN ('prepare','issue','complete','cancel-transfer','status','enroll','reserve','register')),
    id TEXT NOT NULL UNIQUE CHECK(length(id)=32),
    lane TEXT NOT NULL CHECK(lane IN ('app','public-app')),
    identity_revision INTEGER NOT NULL CHECK(identity_revision>0),
    request_digest BLOB NOT NULL CHECK(length(request_digest)=32),
    client_data_hash BLOB NOT NULL CHECK(length(client_data_hash)=32),
    preference_revision INTEGER NOT NULL DEFAULT 0 CHECK(preference_revision>=0),
    device_revision INTEGER NOT NULL DEFAULT 0 CHECK(device_revision>=0),
    enrollment_claimed INTEGER NOT NULL DEFAULT 0 CHECK(enrollment_claimed IN (0,1) AND (enrollment_claimed=0 OR operation='enroll')),
    expires_unix INTEGER NOT NULL,
    PRIMARY KEY(family_id,operation)
) STRICT;
CREATE INDEX reminder_apple_bootstraps_expiry ON reminder_apple_bootstraps(expires_unix);

CREATE TABLE reminder_apple_attest_keys (
    key_id BLOB PRIMARY KEY NOT NULL CHECK(length(key_id)=32),
    app_id_hash BLOB NOT NULL CHECK(length(app_id_hash)=32),
    production INTEGER NOT NULL CHECK(production IN (0,1)),
    incarnation TEXT NOT NULL REFERENCES account_incarnations(incarnation) ON DELETE CASCADE,
    public_key_der BLOB NOT NULL CHECK(length(public_key_der) BETWEEN 1 AND 512),
    counter INTEGER NOT NULL DEFAULT 0 CHECK(counter BETWEEN 0 AND 4294967295)
) STRICT;
CREATE INDEX reminder_apple_attest_keys_incarnation ON reminder_apple_attest_keys(incarnation);
