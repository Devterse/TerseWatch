package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// Defect B2: each disk path is forecast on its own. "/" is flat at 10%,
// "/data" grows 80% -> 90% over 2 days (+5%p/day, full in ~2 days); the old
// merged average showed a normal ~50% line.
func TestBuildReportDiskPerPath(t *testing.T) {
	now := time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)
	st := &reportStore{series: map[string][]domain.MetricPoint{
		"web|disk.used_percent{path=/}|1h":     linear(now, 48, time.Hour, 10, 0),
		"web|disk.used_percent{path=/data}|1h": linear(now, 48, time.Hour, 80, 5),
	}}
	got, err := BuildReport(context.Background(), st, []config.Target{{Name: "web", Type: config.TypeHost}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"⚠️ 조기 경보 1건",
		"- web[/data] 디스크 사용률 90% · 하루 +5.0%p → 약 2일 후 100% 도달 예상",
		"정상\n- web[/] 디스크 사용률 10% · 하루 +0.0%p",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "web 디스크") || strings.Contains(got, "50%") {
		t.Errorf("paths merged:\n%s", got)
	}
}

// Other checks are per series too: two Redis instances' TTL ratios and two
// Hikari pools are reported separately, each naming its labels.
func TestBuildReportOtherChecksPerSeries(t *testing.T) {
	now := time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)
	st := &reportStore{series: map[string][]domain.MetricPoint{
		"cache|redis.keys_without_ttl_ratio{db=0}|raw":    {{At: now.Add(-time.Minute), Value: 0.9}},
		"cache|redis.keys_without_ttl_ratio{db=1}|raw":    {{At: now.Add(-time.Minute), Value: 0.1}},
		"app|hikaricp.connections.pending{pool=main}|5m":  {{At: now.Add(-time.Hour), Value: 0, Max: 0}},
		"app|hikaricp.connections.pending{pool=batch}|5m": {{At: now.Add(-time.Hour), Value: 1, Max: 4}},
		"host|mem.used_percent{numa=0}|1h":                linear(now, 48, time.Hour, 40, 3),
		"host|mem.used_percent{numa=1}|1h":                linear(now, 48, time.Hour, 40, 0),
		"db|mysql.slow_queries{instance=a}|1h":            {{At: now.Add(-47 * time.Hour), Value: 0}, {At: now.Add(-24 * time.Hour), Value: 10}, {At: now.Add(-time.Hour), Value: 60}},
		"db|mysql.slow_queries{instance=b}|1h":            {{At: now.Add(-47 * time.Hour), Value: 0}, {At: now.Add(-24 * time.Hour), Value: 10}, {At: now.Add(-time.Hour), Value: 20}},
	}}
	targets := []config.Target{
		{Name: "cache", Type: config.TypeRedis}, {Name: "app", Type: config.TypeHTTP},
		{Name: "host", Type: config.TypeHost}, {Name: "db", Type: config.TypeMySQL},
	}
	got, err := BuildReport(context.Background(), st, targets, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"cache{db=0} TTL 없는 키 비율 90%",
		"cache{db=1} TTL 없는 키 비율 10%",
		"app{pool=batch} 커넥션 풀 대기 발생 (24h 최대 4건)",
		"app{pool=main} 커넥션 풀 대기 없음",
		"host{numa=0} 메모리 46% · 하루 +3.0%p (증가 추세)",
		"host{numa=1} 메모리 40% · 하루 +0.0%p",
		"db{instance=a} 슬로우 쿼리 24h 50건 (전일 10건) — 증가",
		"db{instance=b} 슬로우 쿼리 24h 10건 (전일 10건)",
		"⚠️ 조기 경보 4건",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// The number of series checked per metric and target is capped.
func TestBuildReportSeriesCap(t *testing.T) {
	now := time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)
	st := &reportStore{series: map[string][]domain.MetricPoint{}}
	for i := 0; i < maxReportSeries+3; i++ {
		st.series[fmt.Sprintf("web|disk.used_percent{path=/d%02d}|1h", i)] = linear(now, 48, time.Hour, 10, 0)
	}
	got, err := BuildReport(context.Background(), st, []config.Target{{Name: "web", Type: config.TypeHost}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(got, "디스크 사용률"); n != maxReportSeries {
		t.Errorf("%d disk lines, want %d:\n%s", n, maxReportSeries, got)
	}
	if !strings.Contains(got, "web disk.used_percent 외 3개 시리즈 생략") {
		t.Errorf("missing omitted-series line:\n%s", got)
	}
}

// A SeriesLabels failure is listed as a failed check, not as missing data.
func TestBuildReportSeriesLabelsError(t *testing.T) {
	now := time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)
	st := &reportStore{err: errors.New("boom")}
	got, err := BuildReport(context.Background(), st, []config.Target{{Name: "web", Type: config.TypeHost}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "조회 실패: web disk.used_percent, web mem.used_percent") {
		t.Errorf("store failure not reported:\n%s", got)
	}
}
