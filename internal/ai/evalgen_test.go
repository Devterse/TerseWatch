package ai

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	httpcollector "github.com/Devterse/TerseWatch/internal/collector/http"
	logcollector "github.com/Devterse/TerseWatch/internal/collector/log"
	"github.com/Devterse/TerseWatch/internal/collector/mysql"
	"github.com/Devterse/TerseWatch/internal/collector/redis"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

// The eval fixtures (testdata/eval/<scenario>/evidence.json) are generated
// by this file, not written by hand: every evidence Summary is produced in
// the exact format of its real producer — the notify formatters the
// incident package uses for rule/topology/change/baseline/similar items
// and the collectors' exported Snapshot formatters (both called directly),
// plus incident's own unexported summaries (mirrored in incidentfmt_test.go,
// kept honest by TestIncidentFormatsMirrorSource) — assembled and numbered the way incident.BuildContext does, and then run
// through the real Masker, so the stored fixtures are already masked.
//
// Regenerate after a format change with:
//
//	go test ./internal/ai -run TestEvalFixturesUpToDate -update-eval-fixtures
//
// and re-check must_cite / key_facts in the scenarios' expected.yaml.
var updateEvalFixtures = flag.Bool("update-eval-fixtures", false, "rewrite testdata/eval/*/evidence.json from the generator")

var evalNow = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)

const evalMetricWindow = 10 * time.Minute

func ago(d time.Duration) time.Time { return evalNow.Add(-d) }
func fp(v float64) *float64         { return &v }

// metricWindow is the input of one incident "metric window" item.
type metricWindow struct {
	target, metric string
	labels         map[string]string
	first, last    float64
	lo, avg, hi    float64
	n              int
}

// evalInput is everything incident.BuildContext would gather.
type evalInput struct {
	inc       domain.Incident
	topology  []domain.TopologyEdge
	changes   []domain.ChangeEvent
	baselines []domain.Baseline
	windows   []metricWindow
	similar   []domain.SimilarIncident
	snapshots map[string][]domain.EvidenceItem // by target; emitted in involved order
	logs      map[string][]domain.EvidenceItem // store-backed error logs by target
}

func evalLabelKey(labels map[string]string) string {
	var sb strings.Builder
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		sb.WriteString(k + "=" + labels[k] + ",")
	}
	return sb.String()
}

// buildEvalContext mirrors incident.BuildContext's evidence assembly.
func buildEvalContext(in evalInput) domain.IncidentContext {
	inc := in.inc
	involved := []string{inc.RootCause}
	for _, t := range inc.Impacted {
		if !slices.Contains(involved, t) {
			involved = append(involved, t)
		}
	}
	changes := slices.Clone(in.changes)
	sort.SliceStable(changes, func(i, j int) bool { return changes[i].At.After(changes[j].At) })
	ic := domain.IncidentContext{Incident: inc, Topology: in.topology, Changes: changes,
		Baselines: in.baselines, Similar: in.similar, CreatedAt: evalNow}

	var ev []domain.EvidenceItem
	for _, a := range inc.Alerts {
		s := notify.FormatAlert(a)
		if a.Message != "" && !strings.Contains(s, a.Message) {
			s += " — " + a.Message
		}
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceRule, Target: a.Target, Summary: s, Priority: domain.PriorityRule})
	}
	if len(inc.Impacted) > 0 || len(in.topology) > 0 {
		s := notify.RootImpactLine(inc)
		if len(in.topology) > 0 {
			parts := make([]string, 0, len(in.topology))
			for _, e := range in.topology {
				parts = append(parts, e.From+"→"+e.To)
			}
			s += "; depends_on: " + strings.Join(parts, ", ")
		}
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceTopology, Target: inc.RootCause, Summary: s, Priority: domain.PriorityRule})
	}
	for _, c := range changes {
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceChange, Target: c.Target,
			Summary:  fmt.Sprintf("%s (%s, %s)", notify.DescribeChange(c), c.At.Format(time.RFC3339), notify.RelTime(c.At, evalNow)),
			Priority: domain.PriorityChange})
	}
	for _, b := range in.baselines {
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceBaseline, Target: b.Target, Summary: notify.FormatBaseline(b), Priority: domain.PriorityBaseline})
	}
	for _, w := range in.windows {
		name := w.metric
		if lk := evalLabelKey(w.labels); lk != "" {
			name += "{" + strings.TrimSuffix(lk, ",") + "}"
		}
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceMetric, Target: w.target,
			Summary: fmt.Sprintf("%s %s %s: %s→%s (min %s / avg %s / max %s, n=%d)",
				w.target, name, "최근 "+notify.FormatDuration(evalMetricWindow),
				notify.FormatValue(w.first, ""), notify.FormatValue(w.last, ""),
				notify.FormatValue(w.lo, ""), notify.FormatValue(w.avg, ""), notify.FormatValue(w.hi, ""), w.n),
			Priority: domain.PriorityBaseline})
	}
	for _, s := range in.similar {
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceSimilarIncident, Target: inc.RootCause,
			Summary:  notify.FormatSimilar(s) + " (" + s.StartedAt.Format("2006-01-02 15:04") + ")",
			Priority: domain.PrioritySimilar})
	}
	for _, t := range involved {
		for _, it := range in.snapshots[t] {
			if it.Target == "" {
				it.Target = t
			}
			it.Summary = textutil.Truncate(it.Summary, 600) // incident maxSnapshotSumLen
			ev = append(ev, it)
		}
	}
	for _, t := range involved {
		ev = append(ev, in.logs[t]...)
	}
	sort.SliceStable(ev, func(i, j int) bool { return ev[i].Priority < ev[j].Priority })
	for i := range ev {
		ev[i].ID = fmt.Sprintf("E%d", i+1)
	}
	ic.Evidence = ev
	return ic
}

// maskEvalContext stores the fixture already masked: every free-text field
// that can reach the prompt or that came from the monitored systems.
func maskEvalContext(m *Masker, ic domain.IncidentContext) domain.IncidentContext {
	ic.Incident.Summary = m.Mask(ic.Incident.Summary)
	ic.Incident.Alerts = slices.Clone(ic.Incident.Alerts)
	for i := range ic.Incident.Alerts {
		ic.Incident.Alerts[i].Message = m.Mask(ic.Incident.Alerts[i].Message)
	}
	ic.Changes = slices.Clone(ic.Changes)
	for i := range ic.Changes {
		d := make(map[string]string, len(ic.Changes[i].Detail))
		for k, v := range ic.Changes[i].Detail {
			d[k] = m.Mask(v)
		}
		ic.Changes[i].Detail = d
	}
	ic.Similar = slices.Clone(ic.Similar)
	for i := range ic.Similar {
		ic.Similar[i].Resolution = m.Mask(ic.Similar[i].Resolution)
	}
	ic.Evidence = slices.Clone(ic.Evidence)
	for i := range ic.Evidence {
		ic.Evidence[i].Summary = m.Mask(ic.Evidence[i].Summary)
	}
	return ic
}

func item(kind domain.EvidenceKind, prio int, summary string) domain.EvidenceItem {
	return domain.EvidenceItem{Kind: kind, Summary: summary, Priority: prio}
}

// redisInfoItems renders parsed INFO fields as the Redis Snapshotter does:
// one evidence item per section line.
func redisInfoItems(info map[string]string) []domain.EvidenceItem {
	var items []domain.EvidenceItem
	for _, s := range redis.InfoSummaries(info) {
		items = append(items, item(domain.EvidenceRedisInfo, domain.PriorityLockOrQ, s))
	}
	return items
}

func alert(rule, target, metric string, labels map[string]string, value, threshold float64, op string, sev domain.Severity, since time.Duration, msg string) domain.AlertEvent {
	return domain.AlertEvent{State: domain.AlertFiring, Rule: rule, Target: target, Signal: "threshold", Metric: metric,
		Labels: labels, Value: value, Threshold: threshold, Op: op, Severity: sev, Since: ago(since), At: evalNow, Message: msg}
}

// Shared topology (config.example.yaml plus a host dependency for disk_full).
var evalTopology = []domain.TopologyEdge{
	{From: "terselog", To: "main-db"}, {From: "terselog", To: "cache"}, {From: "terselog-log", To: "terselog"},
}

// Spring Boot log line as the log collector sees it (msg is what follows the
// logger).
func springLog(at time.Time, level, thread, logger, msg string) string {
	return fmt.Sprintf("%s %5s 1 --- [%s] %s : %s", at.Format("2006-01-02 15:04:05.000"), level, thread, logger, msg)
}

func evalScenarioInputs() map[string]evalInput {
	lockBatchSQL := "UPDATE orders SET status = 'archived', archived_by = 'batch-nightly' WHERE created_at < '2026-08-01 00:00:00' AND status IN ('paid', 'shipped')"
	lockAppSQL := "UPDATE orders SET status = 'paid', paid_at = NOW(), payer_email = 'kim.minsu@example.com' WHERE id = 99812"
	lockApp2SQL := "UPDATE orders SET status = 'paid', paid_at = NOW(), payer_email = 'lee.jiwoo@example.com' WHERE id = 99815"
	lockTimeout := springLog(ago(8*time.Second), "ERROR", "nio-8080-exec-7", "o.h.engine.jdbc.spi.SqlExceptionHelper", "Lock wait timeout exceeded; try restarting transaction")
	hikari := springLog(ago(3*time.Second), "ERROR", "nio-8080-exec-2", "o.h.engine.jdbc.spi.SqlExceptionHelper", "HikariPool-1 - Connection is not available, request timed out after 30000ms (total=20, active=20, idle=0, waiting=48)")
	npe := springLog(ago(2*time.Second), "ERROR", "nio-8080-exec-3", "o.a.c.c.C.[.[.[/].[dispatcherServlet]",
		`Servlet.service() for servlet [dispatcherServlet] threw exception [Request processing failed: java.lang.NullPointerException: Cannot invoke "com.terselog.coupon.Coupon.getRate()" because "coupon" is null] with root cause`)
	noSpace := springLog(ago(4*time.Second), "ERROR", "logback-1", "c.t.access.AccessLogWriter", "java.io.IOException: No space left on device")
	noSpaceUpload := springLog(ago(6*time.Second), "ERROR", "nio-8080-exec-9", "c.t.upload.UploadService", "upload failed for user kim.minsu@example.com: java.io.IOException: No space left on device")

	return map[string]evalInput{
		"redis_maxmemory_eviction": {
			inc: domain.Incident{ID: 101, Signature: domain.IncidentSignature{RootCause: "cache", Rule: "redis_evictions", Signal: "threshold"},
				RootCause: "cache", Impacted: []string{"terselog"}, Severity: domain.SeverityCritical, Status: domain.IncidentOpen,
				Summary: "root cause: cache / impact: terselog", StartedAt: ago(5 * time.Minute),
				Alerts: []domain.AlertEvent{
					alert("redis_evictions", "cache", "redis.evicted_keys_rate", nil, 850, 100, ">", domain.SeverityCritical, 5*time.Minute, "redis.evicted_keys_rate 850 > 100 (5m)"),
					alert("http_latency_p95", "terselog", "http.server.requests.p95_ms", nil, 1400, 1000, ">", domain.SeverityWarning, 4*time.Minute, "http.server.requests.p95_ms 1400 > 1000 (3m)"),
				}},
			topology: evalTopology,
			baselines: []domain.Baseline{
				{Target: "cache", Metric: "redis.evicted_keys_rate", Current: 850, LastWeek: fp(0), Rolling24h: fp(0.4)},
				{Target: "terselog", Metric: "http.server.requests.p95_ms", Current: 1400, LastWeek: fp(180), Rolling24h: fp(210), Unit: "ms"},
				{Target: "cache", Metric: "redis.memory_usage_percent", Current: 100, LastWeek: fp(61), Rolling24h: fp(66), Unit: "%"},
				{Target: "cache", Metric: "redis.connected_clients", Current: 42, LastWeek: fp(40), Rolling24h: fp(41)},
			},
			windows: []metricWindow{
				{target: "cache", metric: "redis.evicted_keys_rate", first: 12, last: 850, lo: 12, avg: 431, hi: 912, n: 40},
				{target: "terselog", metric: "http.server.requests.p95_ms", first: 220, last: 1400, lo: 210, avg: 760, hi: 1520, n: 20},
			},
			similar: []domain.SimilarIncident{{IncidentID: 64, StartedAt: time.Date(2026, 9, 2, 3, 10, 0, 0, time.UTC), Duration: 25 * time.Minute,
				Resolution: "maxmemory 2G→4G, TTL 없는 session:* 키 정리 요청", Match: domain.MatchSignature}},
			snapshots: map[string][]domain.EvidenceItem{
				"cache": append(redisInfoItems(map[string]string{
					"used_memory_human": "2.00G", "used_memory_peak_human": "2.00G", "maxmemory_human": "2.00G", "maxmemory_policy": "allkeys-lru", "mem_fragmentation_ratio": "1.08",
					"instantaneous_ops_per_sec": "18234", "evicted_keys": "512340", "expired_keys": "1204", "keyspace_hits": "88123412", "keyspace_misses": "40211876", "rejected_connections": "0", "total_connections_received": "10422",
					"connected_clients": "42", "blocked_clients": "0", "maxclients": "10000",
					"redis_version": "7.2.4", "uptime_in_seconds": "1209600", "role": "master",
					"db0": "keys=1843221,expires=12044,avg_ttl=86123000",
				}),
					item(domain.EvidenceQuery, domain.PriorityLockOrQ, redis.SlowlogSummary(4412, time.Date(2026, 11, 20, 8, 57, 41, 0, time.UTC), 18200*time.Microsecond,
						[]string{"SET", "session:7c1e2a4b9d0f", "{\"uid\":91822}"})),
				),
				"terselog": {item(domain.EvidenceMetric, domain.PriorityLockOrQ, httpcollector.HealthSummary("UP", map[string]string{"db": "UP", "diskSpace": "UP", "ping": "UP", "redis": "UP"}))},
			},
		},
		"db_lock_contention": {
			inc: domain.Incident{ID: 102, Signature: domain.IncidentSignature{RootCause: "main-db", Rule: "mysql_lock_waits", Signal: "threshold"},
				RootCause: "main-db", Impacted: []string{"terselog", "terselog-log"}, Severity: domain.SeverityCritical, Status: domain.IncidentOpen,
				Summary: "root cause: main-db / impact: terselog, terselog-log", StartedAt: ago(3 * time.Minute),
				Alerts: []domain.AlertEvent{
					alert("mysql_lock_waits", "main-db", "mysql.innodb_row_lock_current_waits", nil, 37, 10, ">", domain.SeverityCritical, 3*time.Minute, "mysql.innodb_row_lock_current_waits 37 > 10 (3m)"),
					alert("app_errors", "terselog-log", "log.errors", nil, 212, 10, ">", domain.SeverityWarning, 2*time.Minute, "log.errors 212 > 10 (1m)"),
				}},
			topology: evalTopology,
			baselines: []domain.Baseline{
				{Target: "main-db", Metric: "mysql.innodb_row_lock_current_waits", Current: 37, LastWeek: fp(0.4), Rolling24h: fp(0.6)},
				{Target: "terselog-log", Metric: "log.errors", Current: 212, LastWeek: fp(1), Rolling24h: fp(2), Unit: "count"},
				{Target: "main-db", Metric: "mysql.connections_usage_percent", Current: 43, LastWeek: fp(27), Rolling24h: fp(29), Unit: "%"},
				{Target: "main-db", Metric: "mysql.threads_running", Current: 41, LastWeek: fp(3), Rolling24h: fp(4)},
				{Target: "main-db", Metric: "mysql.innodb_trx_oldest_seconds", Current: 412, LastWeek: fp(1), Rolling24h: fp(2), Unit: "s"},
			},
			windows: []metricWindow{
				{target: "main-db", metric: "mysql.innodb_row_lock_current_waits", first: 0, last: 37, lo: 0, avg: 18.4, hi: 41, n: 40},
				{target: "terselog-log", metric: "log.errors", first: 0, last: 212, lo: 0, avg: 96, hi: 230, n: 40},
			},
			snapshots: map[string][]domain.EvidenceItem{
				"main-db": {
					item(domain.EvidenceQuery, domain.PriorityLockOrQ, mysql.RunningQuerySummary("8121", "batch", "shop", "Query", "412", "updating", lockBatchSQL)),
					item(domain.EvidenceQuery, domain.PriorityLockOrQ, mysql.RunningQuerySummary("8812", "app", "shop", "Query", "38", "updating", lockAppSQL)),
					item(domain.EvidenceLock, domain.PriorityLockOrQ, mysql.LockWaitSummary("8812", "8121", "38", "shop", "orders", lockAppSQL, lockBatchSQL)),
					item(domain.EvidenceLock, domain.PriorityLockOrQ, mysql.LockWaitSummary("8815", "8121", "36", "shop", "orders", lockApp2SQL, lockBatchSQL)),
					item(domain.EvidenceMetric, domain.PriorityOther, mysql.StatusSummary(map[string]float64{"threads_connected": 64.0, "threads_running": 41.0, "max_used_connections": 70.0, "innodb_row_lock_current_waits": 37.0, "innodb_row_lock_waits": 15422.0, "slow_queries": 1204.0, "aborted_connects": 3.0, "uptime": 1209600.0})),
				},
				"terselog":     {item(domain.EvidenceMetric, domain.PriorityLockOrQ, httpcollector.HealthSummary("UP", map[string]string{"db": "UP", "diskSpace": "UP", "ping": "UP", "redis": "UP"}))},
				"terselog-log": {item(domain.EvidenceLog, domain.PriorityLog, logcollector.TemplateLine(212, ago(8*time.Second), lockTimeout))},
			},
			logs: map[string][]domain.EvidenceItem{
				"terselog-log": {{Kind: domain.EvidenceLog, Target: "terselog-log", Priority: domain.PriorityLog, Summary: storedLogSummary(50, ago(8*time.Second).Format("15:04:05"), lockTimeout)}},
			},
		},
		"connection_pool_exhaustion": {
			inc: domain.Incident{ID: 103, Signature: domain.IncidentSignature{RootCause: "terselog", Rule: "hikari_pending", Signal: "threshold"},
				RootCause: "terselog", Impacted: []string{"terselog-log"}, Severity: domain.SeverityCritical, Status: domain.IncidentOpen,
				Summary: "root cause: terselog / impact: terselog-log", StartedAt: ago(5 * time.Minute),
				Alerts: []domain.AlertEvent{
					alert("hikari_pending", "terselog", "hikaricp.connections.pending", nil, 48, 5, ">", domain.SeverityCritical, 5*time.Minute, "hikaricp.connections.pending 48 > 5 (5m)"),
					alert("app_errors", "terselog-log", "log.errors", nil, 512, 10, ">", domain.SeverityWarning, 4*time.Minute, "log.errors 512 > 10 (1m)"),
				}},
			topology: evalTopology,
			changes: []domain.ChangeEvent{
				{Target: "terselog", Kind: domain.ChangeConfigChange, At: ago(2*time.Hour + 10*time.Minute), Detail: map[string]string{
					"path": "/etc/terselog/application.yml", "old_mtime": "2026-11-12T02:11:09Z", "new_mtime": "2026-11-20T06:50:00Z", "old_size": "4210", "new_size": "4232"}},
			},
			baselines: []domain.Baseline{
				{Target: "terselog", Metric: "hikaricp.connections.pending", Current: 48, LastWeek: fp(0), Rolling24h: fp(0.2)},
				{Target: "terselog-log", Metric: "log.errors", Current: 512, LastWeek: fp(1), Rolling24h: fp(2), Unit: "count"},
				{Target: "terselog", Metric: "hikaricp.connections.active", Current: 20, LastWeek: fp(6), Rolling24h: fp(7)},
				{Target: "terselog", Metric: "http.server.requests.p95_ms", Current: 9800, LastWeek: fp(190), Rolling24h: fp(220), Unit: "ms"},
				{Target: "terselog", Metric: "http.server.requests.count", Current: 1830, LastWeek: fp(1710), Rolling24h: fp(1650)},
			},
			windows: []metricWindow{
				{target: "terselog", metric: "hikaricp.connections.pending", first: 0, last: 48, lo: 0, avg: 29, hi: 52, n: 40},
				{target: "terselog-log", metric: "log.errors", first: 0, last: 512, lo: 0, avg: 240, hi: 540, n: 40},
			},
			similar: []domain.SimilarIncident{{IncidentID: 31, StartedAt: time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC), Duration: 30 * time.Minute,
				Resolution: "커넥션 풀 20→40, 슬로우 쿼리 인덱스 추가 요청 (report_daily)", Match: domain.MatchSignature}},
			snapshots: map[string][]domain.EvidenceItem{
				"terselog":     {item(domain.EvidenceMetric, domain.PriorityLockOrQ, httpcollector.HealthSummary("DOWN", map[string]string{"db": "DOWN", "diskSpace": "UP", "ping": "UP", "redis": "UP"}))},
				"terselog-log": {item(domain.EvidenceLog, domain.PriorityLog, logcollector.TemplateLine(512, ago(3*time.Second), hikari))},
			},
			logs: map[string][]domain.EvidenceItem{
				"terselog-log": {{Kind: domain.EvidenceLog, Target: "terselog-log", Priority: domain.PriorityLog, Summary: storedLogSummary(50, ago(3*time.Second).Format("15:04:05"), hikari)}},
			},
		},
		"disk_full": {
			inc: domain.Incident{ID: 104, Signature: domain.IncidentSignature{RootCause: "host", Rule: "disk_almost_full", Signal: "threshold"},
				RootCause: "host", Impacted: []string{"main-db", "terselog", "terselog-log"}, Severity: domain.SeverityCritical, Status: domain.IncidentOpen,
				Summary: "root cause: host / impact: main-db, terselog, terselog-log", StartedAt: ago(5 * time.Minute),
				Alerts: []domain.AlertEvent{
					alert("disk_almost_full", "host", "disk.used_percent", map[string]string{"path": "/var"}, 99.2, 90, ">", domain.SeverityCritical, 5*time.Minute, "disk.used_percent{path=/var} 99.2 > 90 (5m)"),
					alert("app_errors", "terselog-log", "log.errors", nil, 74, 10, ">", domain.SeverityWarning, 2*time.Minute, "log.errors 74 > 10 (1m)"),
				}},
			topology: append(slices.Clone(evalTopology), domain.TopologyEdge{From: "main-db", To: "host"}, domain.TopologyEdge{From: "terselog", To: "host"}),
			baselines: []domain.Baseline{
				{Target: "host", Metric: "disk.used_percent", Labels: map[string]string{"path": "/var"}, Current: 99.2, LastWeek: fp(71), Rolling24h: fp(88), Unit: "%"},
				{Target: "terselog-log", Metric: "log.errors", Current: 74, LastWeek: fp(1), Rolling24h: fp(2), Unit: "count"},
				{Target: "host", Metric: "mem.used_percent", Current: 41, LastWeek: fp(40), Rolling24h: fp(42), Unit: "%"},
				{Target: "host", Metric: "cpu.percent", Current: 22, LastWeek: fp(19), Rolling24h: fp(21), Unit: "%"},
			},
			windows: []metricWindow{
				{target: "host", metric: "disk.used_percent", labels: map[string]string{"path": "/var"}, first: 97.1, last: 99.2, lo: 97.1, avg: 98.3, hi: 99.2, n: 40},
				{target: "terselog-log", metric: "log.errors", first: 0, last: 74, lo: 0, avg: 31, hi: 80, n: 40},
			},
			snapshots: map[string][]domain.EvidenceItem{
				"main-db": {
					item(domain.EvidenceQuery, domain.PriorityLockOrQ, mysql.RunningQuerySummary("9311", "app", "shop", "Query", "95", "waiting for handler commit",
						"INSERT INTO access_log (member_id, path, ip, created_at) VALUES (88123, '/api/orders', '10.20.3.41', NOW())")),
					item(domain.EvidenceLock, domain.PriorityLockOrQ, "mysql innodb lock waits: none"),
					item(domain.EvidenceMetric, domain.PriorityOther, mysql.StatusSummary(map[string]float64{"threads_connected": 58.0, "threads_running": 31.0, "max_used_connections": 66.0, "innodb_row_lock_current_waits": 0.0, "innodb_row_lock_waits": 412.0, "slow_queries": 233.0, "aborted_connects": 0.0, "uptime": 3456000.0})),
				},
				"terselog":     {item(domain.EvidenceMetric, domain.PriorityLockOrQ, httpcollector.HealthSummary("DOWN", map[string]string{"diskSpace": "DOWN", "db": "UP", "ping": "UP", "redis": "UP"}))},
				"terselog-log": {item(domain.EvidenceLog, domain.PriorityLog, logcollector.TemplateLine(74, ago(4*time.Second), noSpace))},
			},
			logs: map[string][]domain.EvidenceItem{
				"terselog-log": {
					{Kind: domain.EvidenceLog, Target: "terselog-log", Priority: domain.PriorityLog, Summary: storedLogSummary(41, ago(4*time.Second).Format("15:04:05"), noSpace)},
					{Kind: domain.EvidenceLog, Target: "terselog-log", Priority: domain.PriorityLog, Summary: storedLogSummary(9, ago(6*time.Second).Format("15:04:05"), noSpaceUpload)},
				},
			},
		},
		"bad_deploy_before_errors": {
			inc: domain.Incident{ID: 105, Signature: domain.IncidentSignature{RootCause: "terselog", Rule: "http_5xx", Signal: "threshold"},
				RootCause: "terselog", Impacted: []string{"terselog-log"}, Severity: domain.SeverityCritical, Status: domain.IncidentOpen,
				Summary: "root cause: terselog / impact: terselog-log", StartedAt: ago(3 * time.Minute),
				Alerts: []domain.AlertEvent{
					alert("http_5xx", "terselog", "http.status", nil, 500, 500, ">=", domain.SeverityCritical, 3*time.Minute, "http.status 500 >= 500 (2m)"),
					alert("app_errors", "terselog-log", "log.errors", nil, 1204, 10, ">", domain.SeverityCritical, 3*time.Minute, "log.errors 1204 > 10 (1m)"),
				}},
			topology: evalTopology,
			changes: []domain.ChangeEvent{
				{Target: "terselog", Kind: domain.ChangeDeploy, At: ago(8 * time.Minute), Detail: map[string]string{"version": "v1.4.2", "commit": "abc123def4567"}},
				{Target: "terselog", Kind: domain.ChangeImageChange, At: ago(7*time.Minute + 29*time.Second), Detail: map[string]string{
					"container": "terselog-app", "old_image": "registry.local/terselog:v1.4.1", "new_image": "registry.local/terselog:v1.4.2",
					"old_image_id": "9b1c2d3e4f50", "new_image_id": "3f2a9c1d0e4b", "started_at": "2026-11-20T08:52:31.118204Z"}},
				{Target: "terselog", Kind: domain.ChangeProcessRestart, At: ago(7*time.Minute + 15*time.Second), Detail: map[string]string{
					"what": "jvm_process", "old_uptime_secs": "1209412", "new_uptime_secs": "14"}},
			},
			baselines: []domain.Baseline{
				{Target: "terselog", Metric: "http.status", Current: 500, LastWeek: fp(200), Rolling24h: fp(200)},
				{Target: "terselog-log", Metric: "log.errors", Current: 1204, LastWeek: fp(1), Rolling24h: fp(2), Unit: "count"},
				{Target: "terselog", Metric: "http.server.requests.p95_ms", Current: 240, LastWeek: fp(190), Rolling24h: fp(210), Unit: "ms"},
				{Target: "terselog", Metric: "http.latency_ms", Current: 35, LastWeek: fp(28), Rolling24h: fp(30), Unit: "ms"},
			},
			windows: []metricWindow{
				{target: "terselog", metric: "http.status", first: 200, last: 500, lo: 200, avg: 380, hi: 500, n: 60},
				{target: "terselog-log", metric: "log.errors", first: 0, last: 1204, lo: 0, avg: 702, hi: 1310, n: 40},
			},
			snapshots: map[string][]domain.EvidenceItem{
				"terselog":     {item(domain.EvidenceMetric, domain.PriorityLockOrQ, httpcollector.HealthSummary("UP", map[string]string{"db": "UP", "diskSpace": "UP", "ping": "UP", "redis": "UP"}))},
				"terselog-log": {item(domain.EvidenceLog, domain.PriorityLog, logcollector.TemplateLine(1204, ago(2*time.Second), npe))},
			},
			logs: map[string][]domain.EvidenceItem{
				"terselog-log": {{Kind: domain.EvidenceLog, Target: "terselog-log", Priority: domain.PriorityLog, Summary: storedLogSummary(50, ago(2*time.Second).Format("15:04:05"), npe)}},
			},
		},
		"insufficient_evidence": {
			inc: domain.Incident{ID: 106, Signature: domain.IncidentSignature{RootCause: "terselog", Rule: "http_latency_p95", Signal: "threshold"},
				RootCause: "terselog", Severity: domain.SeverityWarning, Status: domain.IncidentOpen,
				Summary: "root cause: terselog", StartedAt: ago(5 * time.Minute),
				Alerts: []domain.AlertEvent{
					alert("http_latency_p95", "terselog", "http.server.requests.p95_ms", nil, 620, 500, ">", domain.SeverityWarning, 5*time.Minute, "http.server.requests.p95_ms 620 > 500 (5m)"),
				}},
			topology: evalTopology,
			baselines: []domain.Baseline{
				{Target: "terselog", Metric: "http.server.requests.p95_ms", Current: 620, Unit: "ms"},
			},
			windows: []metricWindow{
				{target: "terselog", metric: "http.server.requests.p95_ms", first: 590, last: 620, lo: 540, avg: 600, hi: 650, n: 20},
			},
			snapshots: map[string][]domain.EvidenceItem{
				"terselog": {{Kind: "snapshot_error", Priority: domain.PriorityOther, Summary: "terselog 증거 스냅샷 실패: 시간 초과"}},
			},
		},
	}
}

func generateEvalFixture(t *testing.T, m *Masker, in evalInput) []byte {
	t.Helper()
	ic := maskEvalContext(m, buildEvalContext(in))
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(ic); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestEvalFixturesUpToDate fails when a stored fixture differs from what the
// generator produces with today's formatters and masker.
func TestEvalFixturesUpToDate(t *testing.T) {
	m, err := NewMasker(nil)
	if err != nil {
		t.Fatal(err)
	}
	inputs := evalScenarioInputs()
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		t.Run(name, func(t *testing.T) {
			want := generateEvalFixture(t, m, inputs[name])
			path := filepath.Join(evalDir, name, "evidence.json")
			if *updateEvalFixtures {
				if err := os.WriteFile(path, want, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s is out of date with the evidence formats/masker; regenerate with -update-eval-fixtures and re-check expected.yaml", path)
			}
		})
	}
}
