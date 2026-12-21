-- TerseWatch schema v4: compact metric tables.
-- metrics_raw becomes a WITHOUT ROWID table keyed by (series_id, ts), which
-- replaces both of its indexes; the bucket-only indexes of metrics_5m and
-- metrics_1h are dropped (retention deletes through the primary keys, per
-- series). A raw sample is identified by (series_id, ts): when an existing
-- table holds several rows for one key, the latest stored row (highest rowid)
-- is kept, the same rule as SaveResult's INSERT OR REPLACE. The copy reads the
-- old (series_id, ts) index in order, so it appends to the new primary key.
CREATE TABLE metrics_raw_v4 (
    series_id INTEGER NOT NULL,
    ts        INTEGER NOT NULL,
    value     REAL    NOT NULL,
    PRIMARY KEY (series_id, ts)
) WITHOUT ROWID;
INSERT OR REPLACE INTO metrics_raw_v4 (series_id, ts, value)
SELECT series_id, ts, value FROM metrics_raw ORDER BY series_id, ts, rowid;
DROP TABLE metrics_raw;
ALTER TABLE metrics_raw_v4 RENAME TO metrics_raw;
DROP INDEX IF EXISTS metrics_5m_bucket;
DROP INDEX IF EXISTS metrics_1h_bucket;
