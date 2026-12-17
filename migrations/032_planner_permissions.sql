CREATE TABLE planner_permissions (
    incarnation TEXT NOT NULL REFERENCES account_incarnations(incarnation) ON DELETE CASCADE,
    handle TEXT NOT NULL CHECK(length(handle) = 32 AND handle NOT GLOB '*[^0-9a-f]*'),
    lane TEXT NOT NULL CHECK(lane IN ('app','preview')),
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
    PRIMARY KEY (incarnation, handle)
) STRICT, WITHOUT ROWID;
