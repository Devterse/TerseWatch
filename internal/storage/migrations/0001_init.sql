-- TerseWatch schema v1. All timestamps are unix milliseconds (UTC).

-- One row per metric identity (target + name + canonical JSON labels).
CREATE TABLE series (
    id     INTEGER PRIMARY KEY,
    target TEXT NOT NULL,
    name   TEXT NOT NULL,
    labels TEXT NOT NULL DEFAULT '{}',
    unit   TEXT NOT NULL DEFAULT '',
    UNIQUE (target, name, labels)
);

CREATE TABLE metrics_raw (
    series_id INTEGER NOT NULL,
    ts        INTEGER NOT NULL,
    value     REAL    NOT NULL
);
CREATE INDEX metrics_raw_series_ts ON metrics_raw (series_id, ts);
CREATE INDEX metrics_raw_ts ON metrics_raw (ts);

CREATE TABLE metrics_5m (
    series_id INTEGER NOT NULL,
    bucket    INTEGER NOT NULL,
    avg       REAL    NOT NULL,
    min       REAL    NOT NULL,
    max       REAL    NOT NULL,
    count     INTEGER NOT NULL,
    PRIMARY KEY (series_id, bucket)
) WITHOUT ROWID;
CREATE INDEX metrics_5m_bucket ON metrics_5m (bucket);

CREATE TABLE metrics_1h (
    series_id INTEGER NOT NULL,
    bucket    INTEGER NOT NULL,
    avg       REAL    NOT NULL,
    min       REAL    NOT NULL,
    max       REAL    NOT NULL,
    count     INTEGER NOT NULL,
    PRIMARY KEY (series_id, bucket)
) WITHOUT ROWID;
CREATE INDEX metrics_1h_bucket ON metrics_1h (bucket);

-- Rollup watermarks: everything strictly before `watermark` has been aggregated.
CREATE TABLE rollup_state (
    name      TEXT PRIMARY KEY,
    watermark INTEGER NOT NULL
);

CREATE TABLE changes (
    id     INTEGER PRIMARY KEY,
    target TEXT    NOT NULL,
    kind   TEXT    NOT NULL,
    at     INTEGER NOT NULL,
    detail TEXT    NOT NULL DEFAULT '{}'
);
CREATE INDEX changes_target_at ON changes (target, at);
CREATE INDEX changes_at ON changes (at);

CREATE TABLE logs (
    id       INTEGER PRIMARY KEY,
    target   TEXT    NOT NULL,
    at       INTEGER NOT NULL,
    level    TEXT    NOT NULL DEFAULT '',
    template TEXT    NOT NULL DEFAULT '',
    message  TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX logs_target_at ON logs (target, at);
CREATE INDEX logs_at ON logs (at);

-- Incidents are never deleted.
CREATE TABLE incidents (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    root_cause  TEXT    NOT NULL,
    rule        TEXT    NOT NULL DEFAULT '',
    signal      TEXT    NOT NULL DEFAULT '',
    impacted    TEXT    NOT NULL DEFAULT '[]',
    severity    TEXT    NOT NULL DEFAULT '',
    status      TEXT    NOT NULL,
    summary     TEXT    NOT NULL DEFAULT '',
    started_at  INTEGER NOT NULL,
    resolved_at INTEGER
);
CREATE INDEX incidents_sig ON incidents (root_cause, rule, signal, started_at);
CREATE INDEX incidents_status ON incidents (status);

CREATE TABLE incident_alerts (
    incident_id INTEGER NOT NULL,
    seq         INTEGER NOT NULL,
    alert       TEXT    NOT NULL,
    PRIMARY KEY (incident_id, seq)
) WITHOUT ROWID;

CREATE TABLE incident_messages (
    incident_id INTEGER NOT NULL,
    seq         INTEGER NOT NULL,
    channel     TEXT    NOT NULL,
    chat_id     INTEGER NOT NULL,
    message_id  INTEGER NOT NULL,
    PRIMARY KEY (incident_id, seq)
) WITHOUT ROWID;

-- Frozen analysis context (JSON). Deleted after Retention.EvidenceBlobs.
CREATE TABLE incident_context (
    incident_id INTEGER PRIMARY KEY,
    created_at  INTEGER NOT NULL,
    blob        TEXT    NOT NULL
);
CREATE INDEX incident_context_created ON incident_context (created_at);

-- Resolutions are never deleted.
CREATE TABLE resolutions (
    id          INTEGER PRIMARY KEY,
    incident_id INTEGER NOT NULL,
    note        TEXT    NOT NULL,
    at          INTEGER NOT NULL,
    chat_id     INTEGER NOT NULL
);
CREATE INDEX resolutions_incident_at ON resolutions (incident_id, at);
