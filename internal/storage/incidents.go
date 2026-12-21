package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// CreateIncident inserts inc (its ID is ignored) together with its alerts
// and message refs and returns the new id. Status defaults to open.
func (s *SQLite) CreateIncident(ctx context.Context, inc domain.Incident) (int64, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	if inc.Status == "" {
		inc.Status = domain.IncidentOpen
	}
	if inc.RootCause == "" {
		inc.RootCause = inc.Signature.RootCause
	}
	impacted, err := marshalImpacted(inc.Impacted)
	if err != nil {
		return 0, err
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("storage: create incident: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `INSERT INTO incidents
		(root_cause, rule, signal, impacted, severity, status, summary, started_at, resolved_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		inc.RootCause, inc.Signature.Rule, inc.Signature.Signal, impacted, string(inc.Severity),
		string(inc.Status), inc.Summary, ms(inc.StartedAt), nullableMS(inc.ResolvedAt))
	if err != nil {
		return 0, fmt.Errorf("storage: create incident: insert: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("storage: create incident: id: %w", err)
	}
	if err := writeChildren(ctx, tx, id, inc); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("storage: create incident: commit: %w", err)
	}
	return id, nil
}

// UpdateIncident replaces every field of incident inc.ID, including its full
// Alerts and Messages lists. Returns domain.ErrNotFound if it does not exist.
// The signature root cause is the incident RootCause.
func (s *SQLite) UpdateIncident(ctx context.Context, inc domain.Incident) error {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	if inc.RootCause == "" {
		inc.RootCause = inc.Signature.RootCause
	}
	impacted, err := marshalImpacted(inc.Impacted)
	if err != nil {
		return err
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: update incident %d: begin: %w", inc.ID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE incidents SET root_cause = ?, rule = ?, signal = ?, impacted = ?,
		severity = ?, status = ?, summary = ?, started_at = ?, resolved_at = ? WHERE id = ?`,
		inc.RootCause, inc.Signature.Rule, inc.Signature.Signal, impacted, string(inc.Severity),
		string(inc.Status), inc.Summary, ms(inc.StartedAt), nullableMS(inc.ResolvedAt), inc.ID)
	if err != nil {
		return fmt.Errorf("storage: update incident %d: %w", inc.ID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("storage: update incident %d: %w", inc.ID, err)
	} else if n == 0 {
		return fmt.Errorf("storage: update incident %d: %w", inc.ID, domain.ErrNotFound)
	}
	for _, q := range []string{`DELETE FROM incident_alerts WHERE incident_id = ?`, `DELETE FROM incident_messages WHERE incident_id = ?`} {
		if _, err := tx.ExecContext(ctx, q, inc.ID); err != nil {
			return fmt.Errorf("storage: update incident %d: clear children: %w", inc.ID, err)
		}
	}
	if err := writeChildren(ctx, tx, inc.ID, inc); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: update incident %d: commit: %w", inc.ID, err)
	}
	return nil
}

func writeChildren(ctx context.Context, tx *sql.Tx, id int64, inc domain.Incident) error {
	for i, a := range inc.Alerts {
		b, err := json.Marshal(a)
		if err != nil {
			return fmt.Errorf("storage: incident %d: marshal alert: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO incident_alerts (incident_id, seq, alert) VALUES (?, ?, ?)`, id, i, string(b)); err != nil {
			return fmt.Errorf("storage: incident %d: insert alert: %w", id, err)
		}
	}
	for i, m := range inc.Messages {
		if _, err := tx.ExecContext(ctx, `INSERT INTO incident_messages (incident_id, seq, channel, chat_id, message_id) VALUES (?, ?, ?, ?, ?)`,
			id, i, m.Channel, m.ChatID, m.MessageID); err != nil {
			return fmt.Errorf("storage: incident %d: insert message: %w", id, err)
		}
	}
	return nil
}

const incidentCols = `id, root_cause, rule, signal, impacted, severity, status, summary, started_at, resolved_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanIncident(sc rowScanner) (domain.Incident, error) {
	var (
		inc                        domain.Incident
		impacted, severity, status string
		started                    int64
		resolved                   sql.NullInt64
		rule, signal               string
	)
	if err := sc.Scan(&inc.ID, &inc.RootCause, &rule, &signal, &impacted, &severity, &status, &inc.Summary, &started, &resolved); err != nil {
		return inc, err
	}
	inc.Signature = domain.IncidentSignature{RootCause: inc.RootCause, Rule: rule, Signal: signal}
	inc.Severity = domain.Severity(severity)
	inc.Status = domain.IncidentStatus(status)
	inc.StartedAt = fromMS(started)
	if resolved.Valid {
		t := fromMS(resolved.Int64)
		inc.ResolvedAt = &t
	}
	if impacted != "" && impacted != "[]" {
		if err := json.Unmarshal([]byte(impacted), &inc.Impacted); err != nil {
			return inc, fmt.Errorf("impacted: %w", err)
		}
	}
	return inc, nil
}

func (s *SQLite) loadChildren(ctx context.Context, inc *domain.Incident) error {
	rows, err := s.r.QueryContext(ctx, `SELECT alert FROM incident_alerts WHERE incident_id = ? ORDER BY seq`, inc.ID)
	if err != nil {
		return fmt.Errorf("alerts: %w", err)
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return fmt.Errorf("alerts: scan: %w", err)
		}
		var a domain.AlertEvent
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			rows.Close()
			return fmt.Errorf("alerts: unmarshal: %w", err)
		}
		inc.Alerts = append(inc.Alerts, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("alerts: %w", err)
	}
	rows.Close()

	rows, err = s.r.QueryContext(ctx, `SELECT channel, chat_id, message_id FROM incident_messages WHERE incident_id = ? ORDER BY seq`, inc.ID)
	if err != nil {
		return fmt.Errorf("messages: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m domain.MessageRef
		if err := rows.Scan(&m.Channel, &m.ChatID, &m.MessageID); err != nil {
			return fmt.Errorf("messages: scan: %w", err)
		}
		inc.Messages = append(inc.Messages, m)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("messages: %w", err)
	}
	return nil
}

// GetIncident returns incident id with alerts and messages, or a wrapped
// domain.ErrNotFound.
func (s *SQLite) GetIncident(ctx context.Context, id int64) (domain.Incident, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	inc, err := scanIncident(s.r.QueryRowContext(ctx, `SELECT `+incidentCols+` FROM incidents WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Incident{}, fmt.Errorf("storage: incident %d: %w", id, domain.ErrNotFound)
	}
	if err != nil {
		return domain.Incident{}, fmt.Errorf("storage: incident %d: %w", id, err)
	}
	if err := s.loadChildren(ctx, &inc); err != nil {
		return domain.Incident{}, fmt.Errorf("storage: incident %d: %w", id, err)
	}
	return inc, nil
}

// OpenIncidents returns all open incidents, oldest first, with children.
func (s *SQLite) OpenIncidents(ctx context.Context) ([]domain.Incident, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	rows, err := s.r.QueryContext(ctx, `SELECT `+incidentCols+` FROM incidents WHERE status = ? ORDER BY started_at, id`,
		string(domain.IncidentOpen))
	if err != nil {
		return nil, fmt.Errorf("storage: open incidents: %w", err)
	}
	var out []domain.Incident
	for rows.Next() {
		inc, err := scanIncident(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("storage: open incidents: scan: %w", err)
		}
		out = append(out, inc)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("storage: open incidents: %w", err)
	}
	rows.Close() // release the read connection before loading children
	for i := range out {
		if err := s.loadChildren(ctx, &out[i]); err != nil {
			return nil, fmt.Errorf("storage: open incidents: %d: %w", out[i].ID, err)
		}
	}
	return out, nil
}

// SaveContext stores (replacing) the frozen analysis context of
// ic.Incident.ID. CreatedAt defaults to now when zero.
func (s *SQLite) SaveContext(ctx context.Context, ic domain.IncidentContext) error {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	id := ic.Incident.ID
	if id <= 0 {
		return errors.New("storage: save context: incident id is required")
	}
	if ic.CreatedAt.IsZero() {
		ic.CreatedAt = time.Now().UTC()
	}
	b, err := json.Marshal(ic)
	if err != nil {
		return fmt.Errorf("storage: save context %d: marshal: %w", id, err)
	}
	if _, err := s.w.ExecContext(ctx, `INSERT INTO incident_context (incident_id, created_at, blob) VALUES (?, ?, ?)
		ON CONFLICT (incident_id) DO UPDATE SET created_at = excluded.created_at, blob = excluded.blob`,
		id, ms(ic.CreatedAt), string(b)); err != nil {
		return fmt.Errorf("storage: save context %d: %w", id, err)
	}
	return nil
}

// LoadContext returns the frozen context of an incident or a wrapped
// domain.ErrNotFound when missing or expired by retention.
func (s *SQLite) LoadContext(ctx context.Context, incidentID int64) (domain.IncidentContext, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var raw string
	err := s.r.QueryRowContext(ctx, `SELECT blob FROM incident_context WHERE incident_id = ?`, incidentID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.IncidentContext{}, fmt.Errorf("storage: context %d: %w", incidentID, domain.ErrNotFound)
	}
	if err != nil {
		return domain.IncidentContext{}, fmt.Errorf("storage: context %d: %w", incidentID, err)
	}
	var ic domain.IncidentContext
	if err := json.Unmarshal([]byte(raw), &ic); err != nil {
		return domain.IncidentContext{}, fmt.Errorf("storage: context %d: unmarshal: %w", incidentID, err)
	}
	return ic, nil
}

// SaveResolution stores a /resolve note. The incident must exist (else a
// wrapped domain.ErrNotFound). At defaults to now when zero.
func (s *SQLite) SaveResolution(ctx context.Context, r domain.Resolution) error {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	if r.At.IsZero() {
		r.At = time.Now().UTC()
	}
	res, err := s.w.ExecContext(ctx, `INSERT INTO resolutions (incident_id, note, at, chat_id)
		SELECT id, ?, ?, ? FROM incidents WHERE id = ?`, r.Note, ms(r.At), r.ChatID, r.IncidentID)
	if err != nil {
		return fmt.Errorf("storage: save resolution %d: %w", r.IncidentID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("storage: save resolution %d: %w", r.IncidentID, err)
	} else if n == 0 {
		return fmt.Errorf("storage: save resolution %d: %w", r.IncidentID, domain.ErrNotFound)
	}
	return nil
}

// Resolutions returns the notes of an incident, newest first.
func (s *SQLite) Resolutions(ctx context.Context, incidentID int64) ([]domain.Resolution, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	rows, err := s.r.QueryContext(ctx, `SELECT note, at, chat_id FROM resolutions WHERE incident_id = ? ORDER BY at DESC, id DESC`, incidentID)
	if err != nil {
		return nil, fmt.Errorf("storage: resolutions %d: %w", incidentID, err)
	}
	defer rows.Close()
	var out []domain.Resolution
	for rows.Next() {
		r := domain.Resolution{IncidentID: incidentID}
		var at int64
		if err := rows.Scan(&r.Note, &at, &r.ChatID); err != nil {
			return nil, fmt.Errorf("storage: resolutions %d: scan: %w", incidentID, err)
		}
		r.At = fromMS(at)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: resolutions %d: %w", incidentID, err)
	}
	return out, nil
}

// SimilarIncidents returns up to limit (default 3) past incidents with the
// same root cause as sig, excluding excludeID and incidents with status
// merged (folded into another incident). Deterministic order:
//  1. signature match (same rule, and same signal when sig.Signal is set)
//     before target-only matches,
//  2. incidents with a resolution note before those without,
//  3. newest first (started_at DESC, id DESC).
//
// Duration is resolved_at - started_at (0 while still open); Resolution is the
// latest note.
func (s *SQLite) SimilarIncidents(ctx context.Context, sig domain.IncidentSignature, excludeID int64, limit int) ([]domain.SimilarIncident, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	if limit <= 0 {
		limit = defaultSimilarLimit
	}
	rows, err := s.r.QueryContext(ctx, `
		SELECT i.id, i.started_at, i.resolved_at,
		       CASE WHEN i.rule = ? AND (? = '' OR i.signal = ?) THEN 1 ELSE 0 END AS sigmatch,
		       (SELECT r.note FROM resolutions r WHERE r.incident_id = i.id ORDER BY r.at DESC, r.id DESC LIMIT 1) AS note
		FROM incidents i
		WHERE i.root_cause = ? AND i.id <> ? AND i.status <> ?
		ORDER BY sigmatch DESC, (note IS NOT NULL) DESC, i.started_at DESC, i.id DESC
		LIMIT ?`,
		sig.Rule, sig.Signal, sig.Signal, sig.RootCause, excludeID, string(domain.IncidentMerged), limit)
	if err != nil {
		return nil, fmt.Errorf("storage: similar incidents %s/%s: %w", sig.RootCause, sig.Rule, err)
	}
	defer rows.Close()
	var out []domain.SimilarIncident
	for rows.Next() {
		var (
			si       domain.SimilarIncident
			started  int64
			resolved sql.NullInt64
			sigmatch int
			note     sql.NullString
		)
		if err := rows.Scan(&si.IncidentID, &started, &resolved, &sigmatch, &note); err != nil {
			return nil, fmt.Errorf("storage: similar incidents: scan: %w", err)
		}
		si.StartedAt = fromMS(started)
		if resolved.Valid && resolved.Int64 >= started {
			si.Duration = time.Duration(resolved.Int64-started) * time.Millisecond
		}
		si.Resolution = note.String
		si.Match = domain.MatchTargetOnly
		if sigmatch == 1 {
			si.Match = domain.MatchSignature
		}
		out = append(out, si)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: similar incidents: %w", err)
	}
	return out, nil
}

func marshalImpacted(v []string) (string, error) {
	if len(v) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("storage: marshal impacted: %w", err)
	}
	return string(b), nil
}

func nullableMS(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return ms(*t)
}
