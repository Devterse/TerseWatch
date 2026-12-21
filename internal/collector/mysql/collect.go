package mysql

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// statusVars is the SHOW GLOBAL STATUS subset read every metrics tick. All
// exist on MySQL 8 and MariaDB 10.x/11.x.
var statusVars = []string{
	"Threads_connected", "Threads_running", "Slow_queries", "Questions",
	"Innodb_row_lock_waits", "Innodb_row_lock_current_waits", "Innodb_row_lock_time",
	"Aborted_connects", "Uptime", "Max_used_connections",
}

func showStatusQuery(names []string) string {
	return "SHOW GLOBAL STATUS WHERE Variable_name IN (" + quoteList(names) + ")"
}

const showVariablesQuery = "SHOW GLOBAL VARIABLES WHERE Variable_name IN ('max_connections')"

func quoteList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = "'" + n + "'"
	}
	return strings.Join(q, ",")
}

// parseKV turns 2-column SHOW output into lower-cased name => numeric value.
// Non-numeric values are skipped.
func parseKV(rows [][]string) map[string]float64 {
	out := make(map[string]float64, len(rows))
	for _, r := range rows {
		if len(r) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(r[1]), 64)
		if err != nil {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(r[0]))] = v
	}
	return out
}

// ---------------------------------------------------------------------------
// liveness
// ---------------------------------------------------------------------------

type livenessCollector struct {
	inst *instance
	fail collector.FailureLog
}

func (c *livenessCollector) Name() string { return "mysql:" + c.inst.name + ":liveness" }

// Collect pings the server. A failed ping is an observation (Up=false), not
// a collector error.
//
// Pool-busy rule (max_conns == 1 only, where liveness shares the single
// connection with metrics/heavy/snapshot): if the ping fails because the ctx
// expired while the pool was fully in use (or the ping had to wait for a
// connection), the server is not reported down. The query holding the
// connection is itself proof the server answered recently; the scheduler
// would otherwise raise a false "down" incident in the middle of a real
// incident's snapshot. We report Up=true plus mysql.liveness_pool_busy=1. A
// genuinely dead server is still detected: the busy query fails with a
// driver error and frees the connection, and the next ping fails normally.
func (c *livenessCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	in := c.inst
	at := in.now()
	res := domain.CollectResult{Target: in.name, Tier: domain.TierLiveness, At: at}
	shared := in.live == in.src
	before := in.live.PoolStats()
	err := in.live.Ping(ctx)
	if err == nil {
		c.fail.OK(in.log, "mysql liveness recovered")
		res.Up = collector.BoolPtr(true)
		if shared {
			res.Metrics = append(res.Metrics, domain.Metric{Target: in.name, Name: "mysql.liveness_pool_busy", Value: 0, At: at})
		}
		return res, nil
	}
	after := in.live.PoolStats()
	if collector.PoolBusy(shared, err, ctx.Err(), before.pool(), after.pool()) {
		in.log.Debug("liveness ping timed out waiting for the shared connection; not reporting down", "in_use", before.InUse, "max_open", before.MaxOpen)
		res.Up = collector.BoolPtr(true)
		res.Metrics = append(res.Metrics, domain.Metric{Target: in.name, Name: "mysql.liveness_pool_busy", Value: 1, At: at})
		return res, nil
	}
	res.Up = collector.BoolPtr(false)
	c.fail.Fail(in.log, "mysql liveness ping failed", err)
	return res, nil
}

// ---------------------------------------------------------------------------
// metrics
// ---------------------------------------------------------------------------

type statusSample struct {
	at     time.Time
	values map[string]float64
}

type metricsCollector struct {
	inst *instance
	prev *statusSample
}

func (c *metricsCollector) Name() string { return "mysql:" + c.inst.name + ":metrics" }

func (c *metricsCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	at := c.inst.now()
	res := domain.CollectResult{Target: c.inst.name, Tier: domain.TierMetrics, At: at}
	rows, err := c.inst.src.Query(ctx, showStatusQuery(statusVars), len(statusVars)+4)
	if err != nil {
		return res, fmt.Errorf("mysql %s: show global status: %w", c.inst.name, err)
	}
	cur := &statusSample{at: at, values: parseKV(rows)}
	// max_connections is static: it is read on the heavy tier and cached, and
	// here only when nothing is cached yet or right after a restart (which
	// may have changed it), so a metrics tick is one round trip.
	vars, ok := c.inst.cachedVariables()
	if !ok || uptimeDecreased(c.prev, cur) {
		if vars, err = c.inst.readVariables(ctx); err != nil {
			return res, fmt.Errorf("mysql %s: show global variables: %w", c.inst.name, err)
		}
	}
	res.Metrics, res.Changes = computeMetrics(c.inst.name, cur, c.prev, vars)
	c.prev = cur
	return res, nil
}

// computeMetrics derives gauges and per-second rates from two status samples
// and detects a server restart (Uptime decreased).
func computeMetrics(target string, cur, prev *statusSample, vars map[string]float64) ([]domain.Metric, []domain.ChangeEvent) {
	at := cur.at
	s := cur.values
	var ms []domain.Metric
	add := func(name string, v float64, unit string) {
		ms = append(ms, domain.Metric{Target: target, Name: name, Value: v, Unit: unit, At: at})
	}
	gauge := func(key, name, unit string) {
		if v, ok := s[key]; ok {
			add(name, v, unit)
		}
	}
	gauge("threads_connected", "mysql.threads_connected", "count")
	gauge("threads_running", "mysql.threads_running", "count")
	gauge("innodb_row_lock_current_waits", "mysql.innodb_row_lock_current_waits", "count")
	gauge("max_used_connections", "mysql.max_used_connections", "count")
	gauge("slow_queries", "mysql.slow_queries", "count")
	gauge("uptime", "mysql.uptime", "s")
	if mc, ok := vars["max_connections"]; ok && mc > 0 {
		add("mysql.max_connections", mc, "count")
		if tc, ok := s["threads_connected"]; ok {
			add("mysql.connections_usage_percent", tc/mc*100, "%")
		}
	}

	var changes []domain.ChangeEvent
	if prev == nil {
		return ms, nil
	}
	restarted := uptimeDecreased(prev, cur)
	if restarted {
		changes = append(changes, domain.ChangeEvent{
			Target: target, Kind: domain.ChangeProcessRestart, At: at,
			Detail: map[string]string{
				"source":        "mysql Uptime",
				"prev_uptime_s": strconv.FormatFloat(prev.values["uptime"], 'f', 0, 64),
				"uptime_s":      strconv.FormatFloat(s["uptime"], 'f', 0, 64),
			},
		})
	}
	dt := at.Sub(prev.at).Seconds()
	if restarted || dt <= 0 {
		return ms, changes // counters reset: skip rates this tick
	}
	rate := func(key, name, unit string, scale float64) {
		v, ok1 := s[key]
		p, ok2 := prev.values[key]
		if !ok1 || !ok2 || v < p {
			return
		}
		add(name, (v-p)/dt*scale, unit)
	}
	rate("questions", "mysql.qps", "1/s", 1)
	rate("slow_queries", "mysql.slow_queries_rate", "1/s", 1)
	rate("innodb_row_lock_waits", "mysql.innodb_row_lock_waits_rate", "1/s", 1)
	rate("innodb_row_lock_time", "mysql.innodb_row_lock_time_rate", "ms/s", 1)
	rate("aborted_connects", "mysql.aborted_connects_rate", "1/s", 1)
	return ms, changes
}

// ---------------------------------------------------------------------------
// heavy (default 5m): slow query increase, max_connections refresh, long
// running queries, InnoDB trx.
// ---------------------------------------------------------------------------

// longRunningQuery counts statements running for 10s or more.
const longRunningQuery = "SELECT COUNT(*), COALESCE(MAX(TIME),0) FROM information_schema.PROCESSLIST " +
	"WHERE COMMAND NOT IN ('Sleep','Daemon','Binlog Dump','Binlog Dump GTID') " +
	"AND ID <> CONNECTION_ID() AND TIME >= 10"

const innodbTrxQuery = "SELECT COUNT(*), COALESCE(MAX(TIMESTAMPDIFF(SECOND, trx_started, NOW())),0), " +
	"COALESCE(SUM(trx_state = 'LOCK WAIT'),0) FROM information_schema.INNODB_TRX"

type heavyCollector struct {
	inst *instance
	prev *statusSample
}

func (c *heavyCollector) Name() string { return "mysql:" + c.inst.name + ":heavy" }

func (c *heavyCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	at := c.inst.now()
	res := domain.CollectResult{Target: c.inst.name, Tier: domain.TierHeavy, At: at}
	add := func(name string, v float64, unit string) {
		res.Metrics = append(res.Metrics, domain.Metric{Target: c.inst.name, Name: name, Value: v, Unit: unit, At: at})
	}
	var errs []error
	attempts := 0

	attempts++
	if rows, err := c.inst.src.Query(ctx, showStatusQuery([]string{"Slow_queries", "Uptime"}), 4); err != nil {
		errs = append(errs, fmt.Errorf("slow queries: %w", err))
	} else {
		cur := &statusSample{at: at, values: parseKV(rows)}
		if inc, ok := counterIncrease(c.prev, cur, "slow_queries"); ok {
			add("mysql.slow_queries_increase", inc, "count")
		}
		c.prev = cur
	}

	attempts++
	if _, err := c.inst.readVariables(ctx); err != nil {
		errs = append(errs, fmt.Errorf("max_connections: %w", err))
	}

	attempts++
	if rows, err := c.inst.selectRows(ctx, longRunningQuery, 1); err != nil {
		errs = append(errs, fmt.Errorf("processlist: %w", err))
	} else if len(rows) == 1 && len(rows[0]) >= 2 {
		add("mysql.long_running_queries", atof(rows[0][0]), "count")
		add("mysql.longest_query_seconds", atof(rows[0][1]), "s")
	}

	attempts++
	if rows, err := c.inst.selectRows(ctx, innodbTrxQuery, 1); err != nil {
		errs = append(errs, fmt.Errorf("innodb_trx: %w", err))
	} else if len(rows) == 1 && len(rows[0]) >= 3 {
		add("mysql.innodb_trx_active", atof(rows[0][0]), "count")
		add("mysql.innodb_trx_oldest_seconds", atof(rows[0][1]), "s")
		add("mysql.innodb_trx_lock_wait", atof(rows[0][2]), "count")
	}

	if len(errs) > 0 {
		err := errors.Join(errs...)
		if len(errs) == attempts {
			return res, fmt.Errorf("mysql %s heavy: %w", c.inst.name, err)
		}
		// Partial failure (often a missing PROCESS privilege): keep what we have.
		c.inst.log.Warn("heavy tier partially failed", "err", err)
	}
	return res, nil
}

// uptimeDecreased reports a server restart between two samples: both have
// Uptime and it went down.
func uptimeDecreased(prev, cur *statusSample) bool {
	if prev == nil {
		return false
	}
	pu, ok1 := prev.values["uptime"]
	u, ok2 := cur.values["uptime"]
	return ok1 && ok2 && u < pu
}

// counterIncrease returns cur-prev of a counter unless there is no previous
// sample or the server restarted / the counter went backwards.
func counterIncrease(prev, cur *statusSample, key string) (float64, bool) {
	if prev == nil || uptimeDecreased(prev, cur) {
		return 0, false
	}
	v, ok1 := cur.values[key]
	p, ok2 := prev.values[key]
	if !ok1 || !ok2 || v < p {
		return 0, false
	}
	return v - p, true
}

func atof(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return v
}

// readVariables reads the SHOW GLOBAL VARIABLES subset (max_connections) and
// caches it for the metrics tier.
func (in *instance) readVariables(ctx context.Context) (map[string]float64, error) {
	rows, err := in.src.Query(ctx, showVariablesQuery, 4)
	if err != nil {
		return nil, err
	}
	vars := parseKV(rows)
	in.mu.Lock()
	in.vars = vars
	in.mu.Unlock()
	return vars, nil
}

// cachedVariables returns the last variables read, if any. The map is never
// mutated after it is stored.
func (in *instance) cachedVariables() (map[string]float64, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.vars, in.vars != nil
}
