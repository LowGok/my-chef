CREATE TABLE native_families_v33 (
    id TEXT PRIMARY KEY NOT NULL CHECK(length(id)=32),
    anchor_hash TEXT NOT NULL UNIQUE REFERENCES sessions(hash) ON DELETE CASCADE,
    platform TEXT NOT NULL CHECK(platform IN ('ios','android')),
    expires_unix INTEGER NOT NULL,
    identity_lane TEXT NOT NULL DEFAULT 'preview' CHECK(identity_lane IN ('preview','app','public-app')),
    identity_revision INTEGER NOT NULL DEFAULT 0 CHECK(identity_revision >= 0)
) STRICT;

INSERT INTO native_families_v33(id,anchor_hash,platform,expires_unix,identity_lane,identity_revision)
SELECT id,anchor_hash,platform,expires_unix,identity_lane,identity_revision FROM native_families;

-- The referencing tables retain their rows and table names. Temporarily remove
-- the external trigger so SQLite can reparse the schema during the rename.
DROP TRIGGER reminder_installation_identity_insert;
DROP TABLE native_families;
ALTER TABLE native_families_v33 RENAME TO native_families;
CREATE INDEX native_families_expiry ON native_families(expires_unix);
CREATE TRIGGER native_family_cleanup AFTER DELETE ON native_families
BEGIN
    DELETE FROM sessions WHERE hash=OLD.anchor_hash;
END;
CREATE TRIGGER reminder_installation_identity_insert BEFORE INSERT ON reminder_installations
WHEN NOT EXISTS(SELECT 1 FROM native_families f WHERE f.id=NEW.family_id AND f.identity_lane=NEW.identity_lane AND f.identity_revision=NEW.identity_revision)
BEGIN SELECT RAISE(ABORT,'reminder family identity mismatch'); END;

CREATE TABLE public_native_identity_policy (
    id INTEGER PRIMARY KEY CHECK(id=1),
    revision INTEGER NOT NULL CHECK(revision>=0),
    active INTEGER NOT NULL CHECK(active IN (0,1)),
    sync_until INTEGER NOT NULL CHECK(sync_until>=0),
    sync_revision INTEGER NOT NULL CHECK(sync_revision>=0),
    CHECK(active=0 OR sync_until=0)
) STRICT;
INSERT INTO public_native_identity_policy VALUES(1,0,0,0,0);
