package mysql

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// recordedStatus is SHOW GLOBAL STATUS output captured from MySQL 8.4
// (tab separated, as printed by `mysql -B`).
const recordedStatus = `Aborted_connects	3
Innodb_row_lock_current_waits	2
Innodb_row_lock_time	12000
Innodb_row_lock_waits	40
Max_used_connections	87
Questions	100000
Slow_queries	12
Threads_connected	80
Threads_running	9
Uptime	86400`

func parseTSV(s string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		rows = append(rows, strings.Split(line, "\t"))
	}
	return rows
}

// fakeSource answers by query prefix/substring and records every query.
type fakeSource struct {
	mu      sync.Mutex
	queries []string
	pingErr error
	answer  func(q string) ([][]string, error)
	// pool simulation for the liveness pool-busy rule
	stats      poolStats
	pingWaits  bool // a failing ping increments WaitCount
	pingCalled int
}

func (f *fakeSource) Ping(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pingCalled++
	if f.pingErr != nil && f.pingWaits {
		f.stats.WaitCount++
	}
	return f.pingErr
}

func (f *fakeSource) PoolStats() poolStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats
}
func (f *fakeSource) Close() error { return nil }
func (f *fakeSource) Query(_ context.Context, q string, maxRows int) ([][]string, error) {
	if err := checkReadOnly(q); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()
	rows, err := f.answer(q)
	if len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	return rows, err
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestSet(src source, clk *clock) domain.TargetSet {
	return newTargetSet("main-db", src, src, config.Intervals{Timeout: config.Duration(2 * time.Second)},
		discard(), clk.now)
}

func metricMap(ms []domain.Metric) map[string]float64 {
	out := map[string]float64{}
	for _, m := range ms {
		out[m.Name] = m.Value
	}
	return out
}

func TestParseKV(t *testing.T) {
	kv := parseKV(append(parseTSV(recordedStatus), []string{"Weird", "ON"}, []string{"short"}))
	if kv["threads_connected"] != 80 || kv["uptime"] != 86400 {
		t.Fatalf("unexpected parse: %v", kv)
	}
	if _, ok := kv["weird"]; ok {
		t.Fatal("non-numeric value must be skipped")
	}
}

func TestMetricsRatesAndRestart(t *testing.T) {
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	status := parseTSV(recordedStatus)
	src := &fakeSource{answer: func(q string) ([][]string, error) {
		switch {
		case strings.HasPrefix(q, "SHOW GLOBAL STATUS"):
			return status, nil
		case strings.HasPrefix(q, "SHOW GLOBAL VARIABLES"):
			return [][]string{{"max_connections", "100"}}, nil
		}
		return nil, errors.New("unexpected " + q)
	}}
	ts := newTestSet(src, clk)
	mc := ts.Collectors[1].Collector
	if !strings.HasSuffix(mc.Name(), ":metrics") {
		t.Fatalf("collector order: %s", mc.Name())
	}
	r1, err := mc.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := metricMap(r1.Metrics)
	if m["mysql.connections_usage_percent"] != 80 || m["mysql.threads_running"] != 9 {
		t.Fatalf("gauges: %v", m)
	}
	if _, ok := m["mysql.qps"]; ok {
		t.Fatal("no rate on first sample")
	}
	if len(r1.Changes) != 0 {
		t.Fatal("no change on first sample")
	}

	// 10s later, counters increased.
	clk.t = clk.t.Add(10 * time.Second)
	status = parseTSV(strings.NewReplacer("Questions\t100000", "Questions\t101000",
		"Slow_queries\t12", "Slow_queries\t17", "Uptime\t86400", "Uptime\t86410").Replace(recordedStatus))
	r2, _ := mc.Collect(context.Background())
	m = metricMap(r2.Metrics)
	if m["mysql.qps"] != 100 || m["mysql.slow_queries_rate"] != 0.5 {
		t.Fatalf("rates: %v", m)
	}
	if len(r2.Changes) != 0 {
		t.Fatalf("unexpected change: %v", r2.Changes)
	}

	// Restart: uptime goes down, counters reset.
	clk.t = clk.t.Add(10 * time.Second)
	status = parseTSV(strings.NewReplacer("Questions\t100000", "Questions\t5", "Uptime\t86400", "Uptime\t3").Replace(recordedStatus))
	r3, _ := mc.Collect(context.Background())
	if len(r3.Changes) != 1 || r3.Changes[0].Kind != domain.ChangeProcessRestart || r3.Changes[0].Target != "main-db" {
		t.Fatalf("expected process_restart, got %v", r3.Changes)
	}
	if _, ok := metricMap(r3.Metrics)["mysql.qps"]; ok {
		t.Fatal("rates must be skipped on restart")
	}
	// Steady again: no duplicate event.
	clk.t = clk.t.Add(10 * time.Second)
	status = parseTSV(strings.NewReplacer("Questions\t100000", "Questions\t15", "Uptime\t86400", "Uptime\t13").Replace(recordedStatus))
	r4, _ := mc.Collect(context.Background())
	if len(r4.Changes) != 0 {
		t.Fatalf("duplicate change: %v", r4.Changes)
	}
}

func TestLiveness(t *testing.T) {
	clk := &clock{t: time.Now()}
	src := &fakeSource{answer: func(string) ([][]string, error) { return nil, nil }}
	ts := newTestSet(src, clk)
	r, err := ts.Collectors[0].Collector.Collect(context.Background())
	if err != nil || r.Up == nil || !*r.Up || r.Tier != domain.TierLiveness {
		t.Fatalf("up: %+v %v", r, err)
	}
	src.pingErr = errors.New("connection refused")
	r, err = ts.Collectors[0].Collector.Collect(context.Background())
	if err != nil || r.Up == nil || *r.Up {
		t.Fatalf("down: %+v %v", r, err)
	}
}

func TestCheckReadOnly(t *testing.T) {
	ok := []string{
		"SELECT VERSION()",
		"  show global status where Variable_name IN ('Uptime')",
		"SELECT /*+ MAX_EXECUTION_TIME(2000) */ COUNT(*) FROM information_schema.PROCESSLIST",
		"SET STATEMENT max_statement_time=2 FOR SELECT 1",
	}
	for _, q := range ok {
		if err := checkReadOnly(q); err != nil {
			t.Errorf("%q refused: %v", q, err)
		}
	}
	bad := []string{
		"DELETE FROM t", "UPDATE t SET a=1", "INSERT INTO t VALUES (1)", "SET GLOBAL max_connections=1",
		"SELECT 1; DROP TABLE t", "SELECT * FROM t FOR UPDATE", "SELECT a INTO OUTFILE '/tmp/x' FROM t",
		"SET STATEMENT max_statement_time=2 FOR DELETE FROM t", "KILL 12", "SELECT SLEEP(10)", "",
	}
	for _, q := range bad {
		if err := checkReadOnly(q); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("%q not refused", q)
		}
	}
}

func TestWithExecLimit(t *testing.T) {
	q := "SELECT COUNT(*) FROM information_schema.INNODB_TRX"
	if got := withExecLimit(flavorMySQL, q, 2*time.Second); got != "SELECT /*+ MAX_EXECUTION_TIME(2000) */ COUNT(*) FROM information_schema.INNODB_TRX" {
		t.Errorf("mysql: %s", got)
	}
	if got := withExecLimit(flavorMariaDB, q, 2*time.Second); got != "SET STATEMENT max_statement_time=2 FOR "+q {
		t.Errorf("mariadb: %s", got)
	}
	if got := withExecLimit(flavorUnknown, q, time.Second); got != q {
		t.Errorf("unknown: %s", got)
	}
	if got := withExecLimit(flavorMySQL, "SHOW GLOBAL STATUS", time.Second); got != "SHOW GLOBAL STATUS" {
		t.Errorf("show must not be rewritten: %s", got)
	}
	for _, f := range []flavor{flavorMySQL, flavorMariaDB} {
		if err := checkReadOnly(withExecLimit(f, q, time.Second)); err != nil {
			t.Errorf("%s limited query refused: %v", f, err)
		}
	}
	if flavorFromVersion("11.4.2-MariaDB-ubu2404") != flavorMariaDB || flavorFromVersion("8.4.3") != flavorMySQL {
		t.Error("flavor detection")
	}
}

func snapshotSource(version string, failMySQL8 bool) *fakeSource {
	return &fakeSource{answer: func(q string) ([][]string, error) {
		switch {
		case strings.Contains(q, "VERSION()"):
			return [][]string{{version}}, nil
		case strings.Contains(q, "FROM information_schema.PROCESSLIST"):
			return [][]string{{"42", "app", "shop", "Query", "35", "updating", "UPDATE orders\n  SET status='x' WHERE id=1"}}, nil
		case strings.Contains(q, "performance_schema.data_lock_waits"):
			if failMySQL8 {
				return nil, errors.New("Error 1146: Table 'performance_schema.data_lock_waits' doesn't exist")
			}
			return [][]string{{"42", "41", "30", "UPDATE orders SET status='x' WHERE id=1", "", "shop", "orders"}}, nil
		case strings.Contains(q, "INNODB_LOCK_WAITS"):
			return [][]string{{"42", "41", "30", "UPDATE orders SET status='x' WHERE id=1", "", "", ""}}, nil
		case strings.HasPrefix(q, "SHOW GLOBAL STATUS"):
			return parseTSV(recordedStatus), nil
		}
		return nil, errors.New("unexpected " + q)
	}}
}

func TestSnapshotMySQL8(t *testing.T) {
	src := snapshotSource("8.4.3", false)
	ts := newTestSet(src, &clock{t: time.Now()})
	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[domain.EvidenceKind]string{}
	for _, it := range ev.Items {
		kinds[it.Kind] = it.Summary
		if it.ID != "" || it.Target != "main-db" {
			t.Errorf("item: %+v", it)
		}
	}
	if !strings.Contains(kinds[domain.EvidenceQuery], `sql="UPDATE orders SET status='x' WHERE id=1"`) {
		t.Errorf("query item: %s", kinds[domain.EvidenceQuery])
	}
	if !strings.Contains(kinds[domain.EvidenceLock], "blocked by thread 41 on shop.orders") {
		t.Errorf("lock item: %s", kinds[domain.EvidenceLock])
	}
	if !strings.Contains(kinds[domain.EvidenceMetric], "threads_running=9") {
		t.Errorf("status item: %s", kinds[domain.EvidenceMetric])
	}
	for _, q := range src.queries {
		if strings.HasPrefix(q, "SELECT ") && !strings.Contains(q, "MAX_EXECUTION_TIME") && !strings.Contains(q, "VERSION()") {
			t.Errorf("SELECT without execution limit: %s", q)
		}
	}
}

func TestSnapshotFallsBackToMariaDBView(t *testing.T) {
	// Version says MySQL but the 8.0 view is missing (e.g. 5.7): must fall back.
	src := snapshotSource("5.7.44", true)
	ts := newTestSet(src, &clock{t: time.Now()})
	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range ev.Items {
		if it.Kind == domain.EvidenceLock && strings.Contains(it.Summary, "blocked by thread 41") {
			found = true
		}
	}
	if !found {
		t.Fatalf("lock wait fallback missing: %+v", ev.Items)
	}
}

func TestSnapshotMariaDBUsesStatementTimeout(t *testing.T) {
	src := snapshotSource("11.4.2-MariaDB", false)
	ts := newTestSet(src, &clock{t: time.Now()})
	if _, err := ts.Snapshotter.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, q := range src.queries {
		if strings.Contains(q, "data_lock_waits") {
			t.Errorf("MariaDB must not query the MySQL 8 view first: %s", q)
		}
		if strings.Contains(q, "PROCESSLIST") && !strings.HasPrefix(q, "SET STATEMENT max_statement_time=2 FOR SELECT") {
			t.Errorf("missing max_statement_time: %s", q)
		}
	}
}

func TestHeavyPartialFailure(t *testing.T) {
	clk := &clock{t: time.Now()}
	slow := "5"
	src := &fakeSource{answer: func(q string) ([][]string, error) {
		switch {
		case strings.Contains(q, "VERSION()"):
			return [][]string{{"8.4.3"}}, nil
		case strings.HasPrefix(q, "SHOW GLOBAL STATUS"):
			return [][]string{{"Slow_queries", slow}, {"Uptime", "100"}}, nil
		case strings.Contains(q, "PROCESSLIST"):
			return [][]string{{"2", "40"}}, nil
		case strings.Contains(q, "INNODB_TRX"):
			return nil, errors.New("Error 1227: Access denied; you need the PROCESS privilege")
		}
		return nil, errors.New("unexpected")
	}}
	hc := newTestSet(src, clk).Collectors[2].Collector
	r, err := hc.Collect(context.Background())
	if err != nil {
		t.Fatalf("partial failure must not error: %v", err)
	}
	m := metricMap(r.Metrics)
	if m["mysql.long_running_queries"] != 2 || m["mysql.longest_query_seconds"] != 40 {
		t.Fatalf("metrics: %v", m)
	}
	slow = "9"
	clk.t = clk.t.Add(5 * time.Minute)
	r, _ = hc.Collect(context.Background())
	if metricMap(r.Metrics)["mysql.slow_queries_increase"] != 4 {
		t.Fatalf("increase: %v", r.Metrics)
	}
}

func TestNewSecretsNotLeaked(t *testing.T) {
	tg := config.Target{Name: "db", Type: config.TypeMySQL, MySQL: &config.MySQLTarget{DSNEnv: "DB_DSN", MaxConns: 5}}
	// Missing env.
	if _, err := New(tg, config.Intervals{}, func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "DB_DSN") {
		t.Fatalf("missing env: %v", err)
	}
	// Invalid DSN containing a password must not be echoed.
	_, err := New(tg, config.Intervals{}, func(string) string { return "user:s3cretpw@tcp(host:3306" })
	if err == nil || strings.Contains(err.Error(), "s3cretpw") {
		t.Fatalf("invalid DSN error leaks or is nil: %v", err)
	}
	// Valid DSN: no connection is made at construction.
	ts, err := New(tg, config.Intervals{}, func(string) string { return "ro:pw@tcp(127.0.0.1:1)/" })
	if err != nil {
		t.Fatal(err)
	}
	if len(ts.Collectors) != 3 || ts.Snapshotter == nil || ts.Close == nil {
		t.Fatalf("target set: %+v", ts)
	}
	if ts.Collectors[2].Interval != 5*time.Minute || ts.Collectors[0].Timeout != 5*time.Second {
		t.Fatalf("defaults: %+v", ts.Collectors)
	}
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPoolIsCapped(t *testing.T) {
	tg := config.Target{Name: "db", Type: config.TypeMySQL, MySQL: &config.MySQLTarget{DSNEnv: "X", MaxConns: 9}}
	ts, err := New(tg, config.Intervals{}, func(string) string { return "ro:pw@tcp(127.0.0.1:1)/" })
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	inst := ts.Snapshotter.(*snapshotter).inst
	mainDB := inst.src.(*dbSource).db
	liveDB := inst.live.(*dbSource).db
	if mainDB == liveDB {
		t.Fatal("max_conns=2 must give liveness its own pool")
	}
	if total := mainDB.Stats().MaxOpenConnections + liveDB.Stats().MaxOpenConnections; total != 2 {
		t.Fatalf("total MaxOpenConnections=%d, want 2", total)
	}

	tg.MySQL.MaxConns = 1
	ts1, err := New(tg, config.Intervals{}, func(string) string { return "ro:pw@tcp(127.0.0.1:1)/" })
	if err != nil {
		t.Fatal(err)
	}
	defer ts1.Close()
	inst1 := ts1.Snapshotter.(*snapshotter).inst
	if inst1.src != inst1.live || inst1.src.(*dbSource).db.Stats().MaxOpenConnections != 1 {
		t.Fatal("max_conns=1 must share a single 1-connection pool")
	}
}

func TestLivenessPoolBusyRule(t *testing.T) {
	expired := func() context.Context {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	busyMetric := func(r domain.CollectResult) (float64, bool) {
		for _, m := range r.Metrics {
			if m.Name == "mysql.liveness_pool_busy" {
				return m.Value, true
			}
		}
		return 0, false
	}
	clk := &clock{t: time.Now()}

	// Shared pool fully in use, ping times out => Up=true + busy=1.
	src := &fakeSource{pingErr: context.DeadlineExceeded, stats: poolStats{InUse: 1, MaxOpen: 1}}
	r, err := newTestSet(src, clk).Collectors[0].Collector.Collect(expired())
	if err != nil || r.Up == nil || !*r.Up {
		t.Fatalf("busy pool must not report down: %+v %v", r, err)
	}
	if v, ok := busyMetric(r); !ok || v != 1 {
		t.Fatalf("busy metric: %v %v", v, ok)
	}

	// Pool idle at start but the ping had to wait (WaitCount rose) => busy.
	src = &fakeSource{pingErr: context.DeadlineExceeded, pingWaits: true, stats: poolStats{InUse: 0, MaxOpen: 1}}
	r, _ = newTestSet(src, clk).Collectors[0].Collector.Collect(expired())
	if !*r.Up {
		t.Fatal("waited-for-pool timeout must not report down")
	}

	// Pool free, real connection error => down.
	src = &fakeSource{pingErr: errors.New("dial tcp: connection refused"), stats: poolStats{InUse: 0, MaxOpen: 1}}
	r, _ = newTestSet(src, clk).Collectors[0].Collector.Collect(context.Background())
	if *r.Up {
		t.Fatal("refused connection must report down")
	}

	// Pool full but the error is not a timeout (server answered with an error) => down.
	src = &fakeSource{pingErr: errors.New("invalid connection"), stats: poolStats{InUse: 1, MaxOpen: 1}}
	r, _ = newTestSet(src, clk).Collectors[0].Collector.Collect(context.Background())
	if *r.Up {
		t.Fatal("non-timeout error must report down")
	}

	// Dedicated liveness pool: a timeout is a real down, never excused.
	mainSrc := &fakeSource{answer: func(string) ([][]string, error) { return nil, nil }, stats: poolStats{InUse: 1, MaxOpen: 1}}
	liveSrc := &fakeSource{pingErr: context.DeadlineExceeded, stats: poolStats{InUse: 1, MaxOpen: 1}}
	ts := newTargetSet("main-db", mainSrc, liveSrc, config.Intervals{}, discard(), clk.now)
	r, _ = ts.Collectors[0].Collector.Collect(expired())
	if *r.Up {
		t.Fatal("dedicated liveness pool timeout must report down")
	}
	if _, ok := busyMetric(r); ok {
		t.Fatal("busy metric only applies to a shared pool")
	}
	if liveSrc.pingCalled != 1 || mainSrc.pingCalled != 0 {
		t.Fatal("liveness must ping through its dedicated pool")
	}
}

func TestUnknownFlavorSkipsSchemaQueries(t *testing.T) {
	versionOK := false
	src := &fakeSource{answer: func(q string) ([][]string, error) {
		switch {
		case strings.Contains(q, "VERSION()"):
			if !versionOK {
				return nil, errors.New("i/o timeout")
			}
			return [][]string{{"8.4.3"}}, nil
		case strings.HasPrefix(q, "SHOW GLOBAL STATUS"):
			return [][]string{{"Slow_queries", "1"}, {"Uptime", "10"}}, nil
		case strings.Contains(q, "PROCESSLIST"):
			return [][]string{{"0", "0"}}, nil
		case strings.Contains(q, "INNODB_TRX"):
			return [][]string{{"0", "0", "0"}}, nil
		}
		return nil, errors.New("unexpected " + q)
	}}
	ts := newTestSet(src, &clock{t: time.Now()})
	hc := ts.Collectors[2].Collector
	r, err := hc.Collect(context.Background())
	if err != nil {
		t.Fatalf("status part still works: %v", err)
	}
	if _, ok := metricMap(r.Metrics)["mysql.long_running_queries"]; ok {
		t.Fatal("schema query ran without a known flavor")
	}
	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range ev.Items {
		// The lock-wait part says it is unknown (never "none") when it
		// could not be read.
		if it.Kind == domain.EvidenceQuery || it.Kind == domain.EvidenceLock && it.Summary != LockWaitsUnavailableSummary {
			t.Fatalf("schema evidence without flavor: %+v", it)
		}
	}
	for _, q := range src.queries {
		if strings.Contains(q, "information_schema") || strings.Contains(q, "performance_schema") {
			t.Fatalf("unlimited schema query sent: %s", q)
		}
	}
	// Detection is retried on the next tick.
	versionOK = true
	r, _ = hc.Collect(context.Background())
	if _, ok := metricMap(r.Metrics)["mysql.long_running_queries"]; !ok {
		t.Fatal("flavor detection not retried")
	}
}
