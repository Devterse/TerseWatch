-- TerseWatch schema v2: notification cooldown marks (Store.LastNotified).
-- One row per notification key; `at` is unix milliseconds (UTC). Rows older
-- than Retention.Changes are pruned by ApplyRetention.
CREATE TABLE notify_marks (
    key TEXT PRIMARY KEY,
    at  INTEGER NOT NULL
);
CREATE INDEX notify_marks_at ON notify_marks (at);
