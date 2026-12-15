ALTER TABLE planner_permissions RENAME TO planner_permissions_before_public_authority;

CREATE TABLE planner_permissions (
    incarnation TEXT NOT NULL REFERENCES account_incarnations(incarnation) ON DELETE CASCADE,
    handle TEXT NOT NULL CHECK(length(handle) = 32 AND handle NOT GLOB '*[^0-9a-f]*'),
    lane TEXT NOT NULL CHECK(lane IN ('app','preview','public-app')),
    public_revision INTEGER NOT NULL,
    notice_revision TEXT NOT NULL,
    fields_digest BLOB NOT NULL,
    recipients TEXT NOT NULL,
    stages INTEGER NOT NULL,
    deadline_ns INTEGER NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('prepared','admitted','cancelled','expired')),
    CHECK((length(notice_revision) BETWEEN 1 AND 100 AND length(fields_digest) = 32
           AND length(recipients) BETWEEN 1 AND 200 AND stages IN (1,7) AND deadline_ns > 0) OR
          (state = 'cancelled' AND notice_revision = '' AND fields_digest = X''
           AND recipients = '' AND stages = 0 AND deadline_ns = 0)),
    CHECK((lane = 'public-app' AND public_revision > 0) OR
          (lane IN ('app','preview') AND public_revision = 0)),
    PRIMARY KEY (incarnation, handle)
) STRICT, WITHOUT ROWID;

INSERT INTO planner_permissions
    (incarnation,handle,lane,public_revision,notice_revision,fields_digest,recipients,stages,deadline_ns,state)
SELECT incarnation,handle,lane,0,notice_revision,fields_digest,recipients,stages,deadline_ns,state
FROM planner_permissions_before_public_authority;

DROP TABLE planner_permissions_before_public_authority;
