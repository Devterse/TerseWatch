package mysql

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

const (
	snapshotMaxRows  = 10  // rows per evidence category
	snapshotQueryLen = 300 // characters of SQL text kept (server side LEFT())
)

// runningQueriesQuery lists active statements, longest first. HOST is not
// selected (client addresses are not needed for root-cause analysis).
const runningQueriesQuery = "SELECT ID, USER, COALESCE(DB,''), COMMAND, TIME, COALESCE(STATE,''), " +
	"LEFT(COALESCE(INFO,''), 300) FROM information_schema.PROCESSLIST " +
	"WHERE COMMAND NOT IN ('Sleep','Daemon','Binlog Dump','Binlog Dump GTID') AND ID <> CONNECTION_ID() " +
	"ORDER BY TIME DESC LIMIT 10"

// Lock-wait evidence sources, by server (see the README support matrix):
//   - MySQL 8.x with performance_schema=ON: performance_schema.data_lock_waits
//     joined to information_schema.INNODB_TRX (waiter, blocker, table).
//   - MySQL 5.7 (5.7.8+) and MariaDB 10.x/11.x:
//     information_schema.INNODB_LOCK_WAITS + INNODB_TRX (waiter, blocker).
//   - MySQL 8.x with performance_schema=OFF (data_lock_waits exists but stays
//     empty) or when neither view is readable: INNODB_TRX rows in LOCK WAIT
//     state (waiter only, blocker unknown).
//
// The source is detected once (SELECT @@performance_schema plus the first
// view that answers) and cached; it is detected again only if the cached
// query fails. All are LIMIT-bounded reads of in-memory InnoDB views.

// lockWaitsMySQL8 uses performance_schema.data_lock_waits (MySQL 8.0+).
const lockWaitsMySQL8 = "SELECT r.trx_mysql_thread_id, b.trx_mysql_thread_id, " +
	"COALESCE(TIMESTAMPDIFF(SECOND, r.trx_wait_started, NOW()),0), " +
	"LEFT(COALESCE(r.trx_query,''), 300), LEFT(COALESCE(b.trx_query,''), 300), COALESCE(w.OBJECT_SCHEMA,''), COALESCE(w.OBJECT_NAME,'') " +
	"FROM performance_schema.data_lock_waits lw " +
	"JOIN information_schema.INNODB_TRX r ON r.trx_id = lw.REQUESTING_ENGINE_TRANSACTION_ID " +
	"JOIN information_schema.INNODB_TRX b ON b.trx_id = lw.BLOCKING_ENGINE_TRANSACTION_ID " +
	"LEFT JOIN performance_schema.data_locks w ON w.ENGINE_LOCK_ID = lw.REQUESTING_ENGINE_LOCK_ID " +
	"ORDER BY 3 DESC LIMIT 10"

// lockWaitsMariaDB uses information_schema.INNODB_LOCK_WAITS (MariaDB, MySQL 5.7).
const lockWaitsMariaDB = "SELECT r.trx_mysql_thread_id, b.trx_mysql_thread_id, " +
	"COALESCE(TIMESTAMPDIFF(SECOND, r.trx_wait_started, NOW()),0), " +
	"LEFT(COALESCE(r.trx_query,''), 300), LEFT(COALESCE(b.trx_query,''), 300), '', '' " +
	"FROM information_schema.INNODB_LOCK_WAITS lw " +
	"JOIN information_schema.INNODB_TRX r ON r.trx_id = lw.requesting_trx_id " +
	"JOIN information_schema.INNODB_TRX b ON b.trx_id = lw.blocking_trx_id " +
	"ORDER BY 3 DESC LIMIT 10"

// lockWaitsFallback works everywhere INNODB_TRX is readable but has no
// blocker information.
const lockWaitsFallback = "SELECT trx_mysql_thread_id, '', " +
	"COALESCE(TIMESTAMPDIFF(SECOND, trx_wait_started, NOW()),0), LEFT(COALESCE(trx_query,''), 300), '', '', '' " +
	"FROM information_schema.INNODB_TRX WHERE trx_state = 'LOCK WAIT' ORDER BY 3 DESC LIMIT 10"

// psEnabledQuery reports whether performance_schema is enabled (1/0).
const psEnabledQuery = "SELECT @@performance_schema"

type lockSource int

const (
	lockSrcUnknown lockSource = iota
	lockSrcDataLockWaits
	lockSrcInnoDBLockWaits
	lockSrcInnoDBTrx
)

func (l lockSource) query() string {
	switch l {
	case lockSrcDataLockWaits:
		return lockWaitsMySQL8
	case lockSrcInnoDBLockWaits:
		return lockWaitsMariaDB
	}
	return lockWaitsFallback
}

type snapshotter struct {
	inst    *instance
	timeout time.Duration

	mu      sync.Mutex
	lockSrc lockSource // cached lock-wait source; lockSrcUnknown until detected
}

// Snapshot captures running queries, InnoDB lock waits and a status summary.
// Each part fails independently; an error is returned only if all fail.
func (s *snapshotter) Snapshot(ctx context.Context) (domain.Evidence, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*s.timeout)
	defer cancel()
	in := s.inst
	ev := domain.Evidence{Target: in.name, At: in.now()}
	var failed []string

	if rows, err := in.selectRows(ctx, runningQueriesQuery, snapshotMaxRows); err != nil {
		failed = append(failed, "processlist")
		in.log.Warn("snapshot: running queries unavailable", "err", err)
	} else {
		ev.Items = append(ev.Items, runningQueryItems(in.name, rows)...)
	}

	if rows, src, err := s.lockWaits(ctx); err != nil {
		failed = append(failed, "lock waits")
		in.log.Warn("snapshot: lock waits unavailable", "err", err)
		ev.Items = append(ev.Items, domain.EvidenceItem{Kind: domain.EvidenceLock, Target: in.name,
			Summary: LockWaitsUnavailableSummary, Priority: domain.PriorityLockOrQ})
	} else {
		ev.Items = append(ev.Items, lockWaitItems(in.name, rows)...)
		if src == lockSrcInnoDBTrx && len(rows) > 0 {
			ev.Items = append(ev.Items, domain.EvidenceItem{Kind: domain.EvidenceLock, Target: in.name,
				Summary: LockWaitsNoBlockerSummary, Priority: domain.PriorityLockOrQ})
		}
	}

	if rows, err := in.src.Query(ctx, showStatusQuery(statusVars), len(statusVars)+4); err != nil {
		failed = append(failed, "status")
		in.log.Warn("snapshot: status unavailable", "err", err)
	} else {
		ev.Items = append(ev.Items, statusItem(in.name, parseKV(rows)))
	}

	if len(failed) == 3 {
		return ev, fmt.Errorf("mysql %s snapshot: all parts failed (%s)", in.name, strings.Join(failed, ", "))
	}
	return ev, nil
}

// lockWaits reads lock waits from the cached source, detecting it first if
// needed. An empty data_lock_waits answer is cross-checked against INNODB_TRX
// (cheap): it is also empty when performance_schema was turned off, and
// "none" must never be claimed from a source that cannot see the waits.
func (s *snapshotter) lockWaits(ctx context.Context) ([][]string, lockSource, error) {
	s.mu.Lock()
	src := s.lockSrc
	s.mu.Unlock()
	if src != lockSrcUnknown {
		rows, err := s.inst.selectRows(ctx, src.query(), snapshotMaxRows)
		if err == nil {
			return s.crossCheck(ctx, rows, src)
		}
		if ctx.Err() != nil {
			return nil, src, err
		}
		s.inst.log.Info("snapshot: cached lock-wait source failed, detecting again", "source", src.name(), "err", err)
		s.setLockSource(lockSrcUnknown)
	}
	var lastErr error
	for _, cand := range s.lockCandidates(ctx) {
		rows, err := s.inst.selectRows(ctx, cand.query(), snapshotMaxRows)
		if err == nil {
			s.setLockSource(cand)
			s.inst.log.Debug("snapshot: lock-wait source detected", "source", cand.name())
			return s.crossCheck(ctx, rows, cand)
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lockSrcUnknown, lastErr
}

// lockCandidates lists the sources to try, best first, for this server.
func (s *snapshotter) lockCandidates(ctx context.Context) []lockSource {
	if s.inst.getFlavor(ctx) == flavorMariaDB {
		return []lockSource{lockSrcInnoDBLockWaits, lockSrcInnoDBTrx}
	}
	if rows, err := s.inst.selectRows(ctx, psEnabledQuery, 1); err == nil && len(rows) == 1 && len(rows[0]) == 1 && rows[0][0] == "0" {
		// performance_schema=OFF: data_lock_waits exists on 8.x but is
		// always empty. 5.7 still has INNODB_LOCK_WAITS; 8.x falls through
		// to INNODB_TRX.
		s.inst.log.Info("snapshot: performance_schema is OFF, lock waits come from information_schema (blocking thread may be unknown)")
		return []lockSource{lockSrcInnoDBLockWaits, lockSrcInnoDBTrx}
	}
	return []lockSource{lockSrcDataLockWaits, lockSrcInnoDBLockWaits, lockSrcInnoDBTrx}
}

// crossCheck backs an empty data_lock_waits answer with INNODB_TRX.
func (s *snapshotter) crossCheck(ctx context.Context, rows [][]string, src lockSource) ([][]string, lockSource, error) {
	if src != lockSrcDataLockWaits || len(rows) > 0 {
		return rows, src, nil
	}
	trx, err := s.inst.selectRows(ctx, lockWaitsFallback, snapshotMaxRows)
	if err != nil {
		// data_lock_waits answered; without the cross-check it is the best
		// available view.
		s.inst.log.Debug("snapshot: INNODB_TRX cross-check failed", "err", err)
		return rows, src, nil
	}
	if len(trx) > 0 {
		return trx, lockSrcInnoDBTrx, nil
	}
	return rows, src, nil
}

func (s *snapshotter) setLockSource(src lockSource) {
	s.mu.Lock()
	s.lockSrc = src
	s.mu.Unlock()
}

func (l lockSource) name() string {
	switch l {
	case lockSrcDataLockWaits:
		return "performance_schema.data_lock_waits"
	case lockSrcInnoDBLockWaits:
		return "information_schema.INNODB_LOCK_WAITS"
	case lockSrcInnoDBTrx:
		return "information_schema.INNODB_TRX"
	}
	return "unknown"
}

func runningQueryItems(target string, rows [][]string) []domain.EvidenceItem {
	items := make([]domain.EvidenceItem, 0, len(rows))
	for _, r := range rows {
		if len(r) < 7 {
			continue
		}
		items = append(items, domain.EvidenceItem{Kind: domain.EvidenceQuery, Target: target,
			Summary: RunningQuerySummary(r[0], r[1], r[2], r[3], r[4], r[5], r[6]), Priority: domain.PriorityLockOrQ})
	}
	return items
}

func lockWaitItems(target string, rows [][]string) []domain.EvidenceItem {
	if len(rows) == 0 {
		return []domain.EvidenceItem{{Kind: domain.EvidenceLock, Target: target, Summary: NoLockWaitsSummary, Priority: domain.PriorityLockOrQ}}
	}
	items := make([]domain.EvidenceItem, 0, len(rows))
	for _, r := range rows {
		if len(r) < 7 {
			continue
		}
		items = append(items, domain.EvidenceItem{Kind: domain.EvidenceLock, Target: target,
			Summary: LockWaitSummary(r[0], r[1], r[2], r[5], r[6], r[3], r[4]), Priority: domain.PriorityLockOrQ})
	}
	return items
}

func statusItem(target string, s map[string]float64) domain.EvidenceItem {
	return domain.EvidenceItem{Kind: domain.EvidenceMetric, Target: target, Summary: StatusSummary(s), Priority: domain.PriorityOther}
}

// ---------------------------------------------------------------------------
// Evidence summary formats of the MySQL Snapshotter. They are exported so
// other packages (the AI eval fixtures) render byte-identical summaries
// instead of copying the format strings.

// NoLockWaitsSummary is the lock-wait evidence when no transaction waits
// (only claimed from a source that can see lock waits).
const NoLockWaitsSummary = "mysql innodb lock waits: none"

// LockWaitsUnavailableSummary is the lock-wait evidence when no lock-wait
// source could be read: lock contention is unknown, not absent.
const LockWaitsUnavailableSummary = "mysql innodb lock waits: unknown (no lock-wait source readable; check the PROCESS grant)"

// LockWaitsNoBlockerSummary accompanies lock waits read from INNODB_TRX only
// (performance_schema=OFF on MySQL 8, or the lock-wait views unreadable).
const LockWaitsNoBlockerSummary = "mysql lock wait source: information_schema.INNODB_TRX only (performance_schema off or lock-wait views unreadable): blocking thread unknown"

// statusSummaryKeys are the SHOW GLOBAL STATUS variables (lower-cased) of the
// status summary, in output order.
var statusSummaryKeys = []string{"threads_connected", "threads_running", "max_used_connections", "innodb_row_lock_current_waits",
	"innodb_row_lock_waits", "slow_queries", "aborted_connects", "uptime"}

// RunningQuerySummary renders one PROCESSLIST row: an empty db becomes "-",
// state is cut to 64 runes and sql is folded to one line and cut to
// snapshotQueryLen runes (a cut adds textutil.Ellipsis).
func RunningQuerySummary(id, user, db, cmd, timeSecs, state, sql string) string {
	return fmt.Sprintf("mysql running query id=%s user=%s db=%s cmd=%s time=%ss state=%q sql=%q",
		id, user, orDash(db), cmd, timeSecs, truncate(state, 64), truncate(oneLine(sql), snapshotQueryLen))
}

// LockWaitSummary renders one InnoDB lock wait. blockingThread, schema/table
// and blockingSQL are optional (empty when the lock-wait view lacks them);
// both statements are folded to one line and cut like RunningQuerySummary.
func LockWaitSummary(waitingThread, blockingThread, waitSecs, schema, table, waitingSQL, blockingSQL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "mysql lock wait: thread %s waiting %ss", waitingThread, waitSecs)
	if blockingThread != "" {
		fmt.Fprintf(&b, " blocked by thread %s", blockingThread)
	}
	if schema != "" || table != "" {
		fmt.Fprintf(&b, " on %s.%s", schema, table)
	}
	fmt.Fprintf(&b, " waiting_sql=%q", truncate(oneLine(waitingSQL), snapshotQueryLen))
	if blockingSQL != "" {
		fmt.Fprintf(&b, " blocking_sql=%q", truncate(oneLine(blockingSQL), snapshotQueryLen))
	}
	return b.String()
}

// StatusSummary renders the status evidence from lower-cased SHOW GLOBAL
// STATUS values, in a fixed key order; absent keys are skipped.
func StatusSummary(status map[string]float64) string {
	parts := make([]string, 0, len(statusSummaryKeys))
	for _, k := range statusSummaryKeys {
		if v, ok := status[k]; ok {
			parts = append(parts, fmt.Sprintf("%s=%g", k, v))
		}
	}
	return "mysql status: " + strings.Join(parts, " ")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// truncate keeps the first n runes of s and appends textutil.Ellipsis when
// it cut (so a cut result is n+1 runes, as before the textutil move).
func truncate(s string, n int) string {
	if cut := textutil.TruncateRunes(s, n); len(cut) < len(s) {
		return cut + textutil.Ellipsis
	}
	return s
}
