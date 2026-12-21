package notify

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestFormatETA(t *testing.T) {
	cases := map[time.Duration]string{
		10 * time.Second: "곧",
		45 * time.Minute: "약 45분 후",
		5 * time.Hour:    "약 5시간 후",
		47 * time.Hour:   "약 47시간 후",
		72 * time.Hour:   "약 3일 후",
	}
	for d, want := range cases {
		if got := FormatETA(d); got != want {
			t.Errorf("FormatETA(%v) = %q, want %q", d, got, want)
		}
	}
}

// A falling trend rule ("<") is forecast downwards with its own limit and
// horizon; a rule on Target "*" covers every target.
func TestBuildReportFallingTrendRule(t *testing.T) {
	now := time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)
	st := &reportStore{series: map[string][]domain.MetricPoint{
		// 100 -> 52 over 48h (-24/day): reaches 40 in ~12h.
		"app|jvm.free_mb|1h": linear(now, 48, time.Hour, 100, -24),
	}}
	r := config.Rule{Name: "free_low", Target: "*", Metric: "jvm.free_mb", Op: "<", Value: 40, Kind: config.RuleKindTrend, Within: config.Duration(24 * time.Hour)}
	got, err := BuildReport(context.Background(), st, []config.Target{{Name: "app", Type: config.TypeHTTP}}, []config.Rule{r}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "- app jvm.free_mb 52 · 하루 -24.0 → 약 12시간 후 40 도달 예상") {
		t.Errorf("falling forecast not warned:\n%s", got)
	}
	// Threshold rules are not forecast.
	r.Kind = config.RuleKindThreshold
	got, _ = BuildReport(context.Background(), st, []config.Target{{Name: "app", Type: config.TypeHTTP}}, []config.Rule{r}, now)
	if strings.Contains(got, "jvm.free_mb 52") {
		t.Errorf("threshold rule forecast:\n%s", got)
	}
}

// Every report check reads data stored under the metric names the
// collectors actually emit (collector/host, http actuator, redis, mysql).
func TestBuildReportCollectorMetricNames(t *testing.T) {
	now := time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)
	// Literal names as emitted by the collectors, not the report constants.
	st := &reportStore{series: map[string][]domain.MetricPoint{
		"host|disk.used_percent{path=/}|1h":      linear(now, 48, time.Hour, 10, 0),
		"host|mem.used_percent|1h":               linear(now, 48, time.Hour, 40, 0),
		"app|hikaricp.connections.pending|5m":    {{At: now.Add(-time.Hour), Value: 0, Max: 0}},
		"cache|redis.keys_without_ttl_ratio|raw": {{At: now.Add(-time.Minute), Value: 0.1}},
		"db|mysql.slow_queries|1h":               {{At: now.Add(-47 * time.Hour), Value: 0}, {At: now.Add(-24 * time.Hour), Value: 10}, {At: now.Add(-time.Hour), Value: 20}},
	}}
	targets := []config.Target{
		{Name: "host", Type: config.TypeHost}, {Name: "app", Type: config.TypeHTTP},
		{Name: "cache", Type: config.TypeRedis}, {Name: "db", Type: config.TypeMySQL},
	}
	got, err := BuildReport(context.Background(), st, targets, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "데이터 부족") || strings.Contains(got, "조회 실패") {
		t.Errorf("a check missed collector data:\n%s", got)
	}
	for _, want := range []string{
		"host[/] 디스크 사용률 10%", "host 메모리 40%", "app 커넥션 풀 대기 없음",
		"cache TTL 없는 키 비율 10%", "db 슬로우 쿼리 24h 10건",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// The report's metric constants are the names the collectors emit: each
// appears as a string literal in the emitting collector's source, so a
// rename on either side fails here. A shared domain constant (read by the
// report as domain.X) must instead be referenced by that collector's source.
func TestReportMetricNamesMatchCollectorSource(t *testing.T) {
	for token, dir := range map[string]string{
		strconv.Quote(MetricDiskUsedPercent):  "host",
		strconv.Quote(MetricMemUsedPercent):   "host",
		strconv.Quote(MetricHikariPending):    "http",
		strconv.Quote(MetricRedisNoTTLRatio):  "redis",
		strconv.Quote(MetricMySQLSlowQueries): "mysql",
		"domain.MetricTLSCertDaysLeft":        "http",
	} {
		files, err := filepath.Glob(filepath.Join("..", "collector", dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("collector/%s sources: %v", dir, err)
		}
		found := false
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), token) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s is not emitted by collector/%s", token, dir)
		}
	}
}
