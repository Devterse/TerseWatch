package mysql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

const waitRow = "UPDATE orders SET status='x' WHERE id=1"

// lockFake answers like a MySQL 8 server whose performance_schema is on
// or off; trxRows is what INNODB_TRX (LOCK WAIT) returns.
type lockFake struct {
	psOff      bool
	psErr      bool
	dlwRows    [][]string
	dlwErr     error
	trxRows    [][]string
	trxErr     error
	ilwMissing bool
}

func (l *lockFake) source() *fakeSource {
	return &fakeSource{answer: func(q string) ([][]string, error) {
		switch {
		case strings.Contains(q, "VERSION()"):
			return [][]string{{"8.4.3"}}, nil
		case strings.Contains(q, "@@performance_schema"):
			if l.psErr {
				return nil, errors.New("Error 1193: Unknown system variable")
			}
			if l.psOff {
				return [][]string{{"0"}}, nil
			}
			return [][]string{{"1"}}, nil
		case strings.Contains(q, "FROM information_schema.PROCESSLIST"):
			return nil, nil
		case strings.Contains(q, "performance_schema.data_lock_waits"):
			return l.dlwRows, l.dlwErr
		case strings.Contains(q, "INNODB_LOCK_WAITS"):
			if l.ilwMissing {
				return nil, errors.New("Error 1109: Unknown table 'INNODB_LOCK_WAITS' in information_schema")
			}
			return nil, nil
		case strings.Contains(q, "FROM information_schema.INNODB_TRX WHERE trx_state = 'LOCK WAIT'"):
			return l.trxRows, l.trxErr
		case strings.HasPrefix(q, "SHOW GLOBAL STATUS"):
			return parseTSV(recordedStatus), nil
		}
		return nil, errors.New("unexpected " + q)
	}}
}

func lockSummaries(ev domain.Evidence) []string {
	var out []string
	for _, it := range ev.Items {
		if it.Kind == domain.EvidenceLock {
			out = append(out, it.Summary)
		}
	}
	return out
}

func countQueries(src *fakeSource, sub string) int {
	src.mu.Lock()
	defer src.mu.Unlock()
	n := 0
	for _, q := range src.queries {
		if strings.Contains(q, sub) {
			n++
		}
	}
	return n
}

// Regression (A1 R3): MySQL 8 with performance_schema=OFF has an empty
// data_lock_waits. The snapshot must read INNODB_TRX instead and never claim
// "none" during a real lock wait. The source is detected once and cached.
func TestLockWaitsPerformanceSchemaOff(t *testing.T) {
	lf := &lockFake{psOff: true, ilwMissing: true, trxRows: [][]string{{"42", "", "30", waitRow, "", "", ""}}}
	src := lf.source()
	ts := newTestSet(src, &clock{t: time.Now()})
	for i := range 2 {
		ev, err := ts.Snapshotter.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		got := lockSummaries(ev)
		want := []string{LockWaitSummary("42", "", "30", "", "", waitRow, ""), LockWaitsNoBlockerSummary}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("snapshot %d: lock evidence %q, want %q", i, got, want)
		}
	}
	if n := countQueries(src, "data_lock_waits"); n != 0 {
		t.Errorf("data_lock_waits queried %d times with performance_schema=OFF", n)
	}
	if n := countQueries(src, "@@performance_schema"); n != 1 {
		t.Errorf("performance_schema probed %d times, want once (cached)", n)
	}
	if n := countQueries(src, "INNODB_LOCK_WAITS"); n != 1 {
		t.Errorf("INNODB_LOCK_WAITS tried %d times, want once (cached detection)", n)
	}
	for _, q := range src.queries {
		if strings.HasPrefix(q, "SELECT ") && !strings.Contains(q, "MAX_EXECUTION_TIME") && !strings.Contains(q, "VERSION()") {
			t.Errorf("SELECT without execution limit: %s", q)
		}
	}
}

// Regression (A1 R3): an empty data_lock_waits (performance_schema state
// unknown) is cross-checked against INNODB_TRX.
func TestLockWaitsEmptyDataLockWaitsCrossChecked(t *testing.T) {
	lf := &lockFake{psErr: true, trxRows: [][]string{{"42", "", "30", waitRow, "", "", ""}}}
	ts := newTestSet(lf.source(), &clock{t: time.Now()})
	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := lockSummaries(ev)
	if len(got) != 2 || got[0] == NoLockWaitsSummary || got[1] != LockWaitsNoBlockerSummary {
		t.Fatalf("lock evidence %q", got)
	}
}

func TestLockWaitsNoneOnlyFromAWorkingSource(t *testing.T) {
	// performance_schema on, nothing waits anywhere: a real "none".
	ts := newTestSet((&lockFake{}).source(), &clock{t: time.Now()})
	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := lockSummaries(ev); len(got) != 1 || got[0] != NoLockWaitsSummary {
		t.Fatalf("lock evidence %q, want none", got)
	}

	// No source readable (e.g. PROCESS grant missing): unknown, not none.
	denied := errors.New("Error 1227: Access denied; you need the PROCESS privilege")
	lf := &lockFake{dlwErr: denied, ilwMissing: true, trxErr: denied}
	ts = newTestSet(lf.source(), &clock{t: time.Now()})
	ev, err = ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := lockSummaries(ev); len(got) != 1 || got[0] != LockWaitsUnavailableSummary {
		t.Fatalf("lock evidence %q, want unavailable", got)
	}
}

func TestLockWaitsCachedSourceRedetectedOnFailure(t *testing.T) {
	lf := &lockFake{dlwRows: [][]string{{"42", "41", "30", waitRow, "", "shop", "orders"}}}
	src := lf.source()
	ts := newTestSet(src, &clock{t: time.Now()})
	if _, err := ts.Snapshotter.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The cached view stops answering (grant revoked): detect again.
	lf.dlwErr = errors.New("Error 1142: SELECT command denied")
	lf.trxRows = [][]string{{"42", "", "30", waitRow, "", "", ""}}
	lf.ilwMissing = true
	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := lockSummaries(ev); len(got) != 2 || got[1] != LockWaitsNoBlockerSummary {
		t.Fatalf("lock evidence after re-detection %q", got)
	}
	if n := countQueries(src, "@@performance_schema"); n != 2 {
		t.Errorf("performance_schema probes = %d, want 2 (initial + re-detection)", n)
	}
}
