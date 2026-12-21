package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestMute(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	m := NewMute(clk.Now)
	if muted, _ := m.Muted(); muted {
		t.Fatal("initially muted")
	}
	until := m.MuteFor(30 * time.Minute)
	if muted, u := m.Muted(); !muted || !u.Equal(until) {
		t.Fatal("expected muted")
	}
	if !m.Suppresses(domain.MsgIncident) || !m.Suppresses(domain.MsgRecovery) || !m.Suppresses(domain.MsgWarning) {
		t.Error("incident/recovery/warning must be suppressed")
	}
	if m.Suppresses(domain.MsgReply) || m.Suppresses(domain.MsgAnalysis) || m.Suppresses(domain.MsgReport) {
		t.Error("replies/analysis/report must never be suppressed")
	}
	clk.Add(30 * time.Minute)
	if muted, _ := m.Muted(); muted {
		t.Error("mute must expire")
	}
	m.MuteFor(time.Hour)
	m.Unmute()
	if muted, _ := m.Muted(); muted {
		t.Error("unmute failed")
	}
	var nilMute *Mute
	if nilMute.Suppresses(domain.MsgIncident) {
		t.Error("nil mute must never suppress")
	}

	// Concurrency smoke test for -race.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.MuteFor(time.Minute)
			m.Muted()
			m.Unmute()
		}()
	}
	wg.Wait()
}

func TestHeartbeat(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method %s", r.Method)
		}
		hits.Add(1)
	}))
	defer srv.Close()
	secretURL := srv.URL + "/ping/uuid-secret"
	h := NewHeartbeat(secretURL, 20*time.Millisecond, srv.Client(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Millisecond)
	defer cancel()
	if err := h.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if hits.Load() < 2 {
		t.Fatalf("hits = %d", hits.Load())
	}

	// Error must not contain the URL; logs must not either.
	logger, buf, mu := captureLogger()
	srv.Close()
	h2 := NewHeartbeat(secretURL, time.Minute, nil, logger)
	err := h2.Ping(context.Background())
	if err == nil || strings.Contains(err.Error(), "uuid-secret") {
		t.Fatalf("err = %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	_ = h2.Run(ctx2)
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(buf.String(), "uuid-secret") {
		t.Fatalf("log leaks url: %s", buf.String())
	}

	if err := NewHeartbeat("", time.Second, nil, nil).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// reportStore is a fake Store with just SeriesLabels/MetricSeriesFor/
// OpenIncidents. series keys are "target|metric|gran" for an unlabelled
// series and "target|metric{k=v}|gran" (FormatLabels) for a labelled one.
type reportStore struct {
	domain.Store
	series map[string][]domain.MetricPoint
	open   []domain.Incident
	err    error // returned by SeriesLabels when set
}

func (s *reportStore) SeriesLabels(_ context.Context, target, metric string) ([]map[string]string, error) {
	if s.err != nil {
		return nil, s.err
	}
	seen := map[string]bool{}
	var out []map[string]string
	keys := make([]string, 0, len(s.series))
	for k := range s.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts := strings.Split(k, "|")
		if parts[0] != target || !strings.HasPrefix(parts[1], metric) {
			continue
		}
		rest := strings.TrimPrefix(parts[1], metric)
		if rest != "" && !strings.HasPrefix(rest, "{") || seen[rest] {
			continue
		}
		seen[rest] = true
		l := map[string]string{}
		for _, kv := range strings.Split(strings.Trim(rest, "{}"), ",") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				l[k] = v
			}
		}
		out = append(out, l)
	}
	return out, nil
}

func (s *reportStore) MetricSeriesFor(_ context.Context, target, metric string, labels map[string]string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error) {
	var out []domain.MetricPoint
	for _, p := range s.series[target+"|"+metric+FormatLabels(labels)+"|"+string(g)] {
		if !p.At.Before(from) && !p.At.After(to) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *reportStore) OpenIncidents(context.Context) ([]domain.Incident, error) { return s.open, nil }

func linear(now time.Time, hours int, step time.Duration, start, perDay float64) []domain.MetricPoint {
	var pts []domain.MetricPoint
	for i := hours; i >= 0; i-- {
		at := now.Add(-time.Duration(i) * step)
		days := at.Sub(now.Add(-time.Duration(hours)*step)).Hours() / 24
		v := start + perDay*days
		pts = append(pts, domain.MetricPoint{At: at, Value: v, Min: v, Max: v, Count: 1})
	}
	return pts
}

func TestBuildReport(t *testing.T) {
	now := time.Date(2026, 12, 19, 8, 30, 0, 0, time.UTC)
	st := &reportStore{series: map[string][]domain.MetricPoint{}, open: []domain.Incident{{ID: 7}}}
	// Disk: 75% -> 82% over 7 days (+1%/day): 18 days left (not warned) with 100% limit.
	st.series["host|disk.used_percent|1h"] = linear(now, 168, time.Hour, 75, 1)
	// Memory: +2%p/day: warned.
	st.series["host|mem.used_percent|1h"] = linear(now, 168, time.Hour, 40, 2)
	// Hikari pending peak 3.
	st.series["app|hikaricp.connections.pending|5m"] = []domain.MetricPoint{{At: now.Add(-time.Hour), Value: 0.5, Max: 3}}
	// Redis TTL ratio 0.6.
	st.series["cache|redis.keys_without_ttl_ratio|raw"] = []domain.MetricPoint{{At: now.Add(-time.Minute), Value: 0.6}}
	// Slow queries: counter 100 -> 110 (prev day) -> 160 (last day).
	st.series["db|mysql.slow_queries|1h"] = []domain.MetricPoint{
		{At: now.Add(-47 * time.Hour), Value: 100},
		{At: now.Add(-24 * time.Hour), Value: 110},
		{At: now.Add(-time.Hour), Value: 160},
	}
	targets := []config.Target{
		{Name: "host", Type: config.TypeHost},
		{Name: "app", Type: config.TypeHTTP},
		{Name: "cache", Type: config.TypeRedis},
		{Name: "db", Type: config.TypeMySQL},
	}
	// Trend rule: disk > 90 → ~8 days left, within its 10d horizon → warn
	// (overrides the default 100% check).
	rules := []config.Rule{{Name: "disk_trend", Target: "host", Metric: MetricDiskUsedPercent, Op: ">", Value: 90, Kind: config.RuleKindTrend, Within: config.Duration(10 * 24 * time.Hour)}}

	got, err := BuildReport(context.Background(), st, targets, rules, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"헬스 리포트 (2026-12-19 08:30 UTC)",
		"진행 중 인시던트 1건: #7",
		"⚠️ 조기 경보 5건",
		"host 디스크 사용률 82% · 하루 +1.0%p → 약 8일 후 90% 도달 예상",
		"host 메모리 54% · 하루 +2.0%p (증가 추세)",
		"app 커넥션 풀 대기 발생 (24h 최대 3건)",
		"cache TTL 없는 키 비율 60%",
		"db 슬로우 쿼리 24h 50건 (전일 10건) — 증가",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// The report honours the rule's Within: ~8 days left is outside a 24h
	// horizon (also the default for a rule without Within) → ok line.
	for _, within := range []time.Duration{24 * time.Hour, 0} {
		short := []config.Rule{rules[0]}
		short[0].Within = config.Duration(within)
		got, _ = BuildReport(context.Background(), st, targets, short, now)
		if !strings.Contains(got, "정상\n- host 디스크 사용률 82% · 하루 +1.0%p") || strings.Contains(got, "도달 예상") || !strings.Contains(got, "조기 경보 4건") {
			t.Errorf("within %v: disk must not be warned:\n%s", within, got)
		}
	}

	// Without trend rule the default disk limit is 100% → 18 days → ok line.
	got, _ = BuildReport(context.Background(), st, targets, nil, now)
	if !strings.Contains(got, "정상\n- host 디스크 사용률 82% · 하루 +1.0%p") {
		t.Errorf("disk should be ok without trend rule:\n%s", got)
	}

	// Empty store → data shortage list, no error.
	got, err = BuildReport(context.Background(), &reportStore{}, targets, nil, now)
	if err != nil || !strings.Contains(got, "데이터 부족:") || !strings.Contains(got, "조기 경보 없음") {
		t.Errorf("empty report: %v\n%s", err, got)
	}

	// Rendering follows now's location, not time.Local.
	kst := time.FixedZone("KST", 9*3600)
	got, _ = BuildReport(context.Background(), &reportStore{}, targets, nil, now.In(kst))
	if !strings.Contains(got, "헬스 리포트 (2026-12-19 17:30 KST)") {
		t.Errorf("timezone not honoured:\n%s", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := BuildReport(ctx, &reportStore{}, targets, nil, now); err == nil {
		t.Error("cancelled ctx must error")
	}
}

func TestSlopePerDay(t *testing.T) {
	now := time.Now()
	s, ok := SlopePerDay(linear(now, 48, time.Hour, 10, 3))
	if !ok || s < 2.999 || s > 3.001 {
		t.Fatalf("slope = %v ok=%v", s, ok)
	}
	if _, ok := SlopePerDay(linear(now, 2, time.Hour, 10, 3)); ok {
		t.Error("too short span must not fit")
	}
}

func TestNextRun(t *testing.T) {
	loc := time.FixedZone("KST", 9*3600)
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, loc)
	got, err := NextRun(now, "08:30", loc)
	if err != nil || !got.Equal(time.Date(2026, 12, 19, 8, 30, 0, 0, loc)) {
		t.Fatalf("got %v %v", got, err)
	}
	got, _ = NextRun(time.Date(2026, 12, 19, 8, 30, 0, 0, loc), "08:30", loc)
	if !got.Equal(time.Date(2026, 12, 20, 8, 30, 0, 0, loc)) {
		t.Fatalf("got %v", got)
	}
	if _, err := NextRun(now, "25:00", loc); err == nil {
		t.Error("invalid time accepted")
	}
	if err := RunDaily(context.Background(), "8h", nil, nil); err == nil {
		t.Error("RunDaily must reject bad time")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RunDaily(ctx, "08:30", loc, func(context.Context) { t.Error("must not run") }); err != nil {
		t.Fatal(err)
	}
	// nil location means Local, not a panic.
	if err := RunDaily(ctx, "08:30", nil, func(context.Context) { t.Error("must not run") }); err != nil {
		t.Fatal(err)
	}
}
