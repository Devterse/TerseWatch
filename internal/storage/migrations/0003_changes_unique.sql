-- TerseWatch schema v3: change events are idempotent.
-- A change event is identified by (target, kind, at, detail), where detail is
-- the canonical JSON written by SaveResult (encoding/json sorts map keys).
-- Re-reported events (e.g. deploy marks replayed after a daemon restart) are
-- dropped by INSERT OR IGNORE. Existing duplicates keep their oldest row.
DELETE FROM changes
WHERE id NOT IN (SELECT MIN(id) FROM changes GROUP BY target, kind, at, detail);
CREATE UNIQUE INDEX changes_identity ON changes (target, kind, at, detail);
