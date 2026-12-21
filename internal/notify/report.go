package notify

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/rule"
	"github.com/Devterse/TerseWatch/internal/stats"
)

// Metric names read by the morning report: exactly the names the collectors
// emit (collector/host, collector/http actuator, collector/redis,
// collector/mysql).
const (
	MetricDiskUsedPercent  = "disk.used_percent"            // host, per path label, %
	MetricMemUsedPercent   = "mem.used_percent"             // host, %
	MetricHikariPending    = "hikaricp.connections.pending" // http (Spring Actuator)
	MetricRedisNoTTLRatio  = "redis.keys_without_ttl_ratio" // redis, sampled ratio 0..1
	MetricMySQLSlowQueries = "mysql.slow_queries"           // mysql, cumulative counter
)

// diskLabel is the Korean label of MetricDiskUsedPercent in report and
// warning lines.
const diskLabel = "디스크 사용률"

// Report thresholds.
const (
	diskWarnWithin      = 14 * 24 * time.Hour // default disk check (no trend rule): warn when full within this
	memWarnSlopePerDay  = 1.0                 // %p per day
	ttlWarnRatio        = 0.3                 // keys without TTL
	slowIncreaseFactor  = 1.5
	slowIncreaseMinimum = 10.0
	trendLookback       = 7 * 24 * time.Hour
	minTrendPoints      = 3
	minTrendSpan        = 6 * time.Hour
)

type reportLine struct {
	warn bool
	text string
}

// ReportStore is the part of domain.Store the morning report reads.
// *storage.SQLite satisfies it.
type ReportStore interface {
	SeriesLabels(ctx context.Context, target, metric string) ([]map[string]string, error)
	MetricSeriesFor(ctx context.Context, target, metric string, labels map[string]string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error)
	OpenIncidents(ctx context.Context) ([]domain.Incident, error)
}

type reportBuilder struct {
	ctx    context.Context
	store  ReportStore
	now    time.Time
	lines  []reportLine
	nodata []string
	failed []string
}

// BuildReport builds the morning health report: disk exhaustion forecast,
// memory growth trend, Hikari pending connections, Redis keys without TTL,
// slow query increase, plus forecasts for every trend rule. Every check runs
// per series (Store.SeriesLabels + MetricSeriesFor): label sets such as disk
// paths are never averaged together, and each line names its labels
// ("web[/data] 디스크 사용률 …"); at most maxReportSeries per metric and target. Store failures of
// individual checks are listed in the report instead of failing it; only a
// cancelled ctx returns an error.
//
// All wall-clock rendering uses now's location (pass now in the configured
// report timezone); the process Local zone is never consulted.
func BuildReport(ctx context.Context, store ReportStore, targets []config.Target, trendRules []config.Rule, now time.Time) (string, error) {
	rb := &reportBuilder{ctx: ctx, store: store, now: now}
	rb.runChecks(targets, trendRules)
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("build report: %w", err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "☀️ TerseWatch 헬스 리포트 (%s %s)\n", now.Format("2006-01-02 15:04"), now.Format("MST"))
	rb.writeOpenIncidents(&b)
	rb.writeLines(&b)
	rb.writeCerts(&b, targets)
	rb.writeGaps(&b)
	return TruncateText(strings.TrimRight(b.String(), "\n"), MaxMessageLen), nil
}

// runChecks runs every forecast (forecastSpecs) and then the per-type checks
// of each target, collecting their lines in rb.
func (rb *reportBuilder) runChecks(targets []config.Target, trendRules []config.Rule) {
	for _, s := range forecastSpecs(targets, trendRules) {
		rb.forecast(s)
	}
	for _, t := range targets {
		switch t.Type {
		case config.TypeHost:
			rb.memoryTrend(t.Name)
		case config.TypeHTTP:
			rb.hikari(t.Name)
		case config.TypeRedis:
			rb.redisTTL(t.Name)
		case config.TypeMySQL:
			rb.slowQueries(t.Name)
		}
	}
}

// writeOpenIncidents writes the open incident ids, if any. A store failure
// (other than domain.ErrNotFound) is recorded in rb.failed.
func (rb *reportBuilder) writeOpenIncidents(b *strings.Builder) {
	open, err := rb.store.OpenIncidents(rb.ctx)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			rb.failed = append(rb.failed, "열린 인시던트")
		}
		return
	}
	if len(open) == 0 {
		return
	}
	ids := make([]string, 0, len(open))
	for _, inc := range open {
		ids = append(ids, "#"+strconv.FormatInt(inc.ID, 10))
	}
	fmt.Fprintf(b, "진행 중 인시던트 %d건: %s\n", len(open), strings.Join(ids, ", "))
}

// writeLines writes the warning section (or "조기 경보 없음") and then the
// normal lines, each in check order.
func (rb *reportBuilder) writeLines(b *strings.Builder) {
	var warns, oks []string
	for _, l := range rb.lines {
		if l.warn {
			warns = append(warns, l.text)
		} else {
			oks = append(oks, l.text)
		}
	}
	if len(warns) > 0 {
		fmt.Fprintf(b, "\n⚠️ 조기 경보 %d건\n", len(warns))
		writeItems(b, warns)
	} else {
		b.WriteString("\n✅ 조기 경보 없음\n")
	}
	if len(oks) > 0 {
		b.WriteString("\n정상\n")
		writeItems(b, oks)
	}
}

// certWarnDays: hosts whose certificate expires within this many days are
// listed in the report's certificate section.
const certWarnDays = 30

// certLookback bounds the raw points read for the latest certificate value:
// the default raw retention, so a host stays in the report while its newest
// point is still stored (an expired certificate on a verifying target stops
// producing points because the probe then fails).
// Equal to domain.DefaultRetention().Raw (checked by a test).
const certLookback = 48 * time.Hour

// certHost is the latest domain.MetricTLSCertDaysLeft value of one host
// (days as written at at).
type certHost struct {
	host string
	days float64
	at   time.Time
}

// writeCerts writes the "인증서 만료" section: every host (label "host" of
// domain.MetricTLSCertDaysLeft, http targets) with a point in the last
// certLookback whose days left now — the newest value minus the days elapsed
// since it was written (the value is deterministic) — is under certWarnDays,
// soonest first. Nothing is written when there is none; a host seen under
// several targets is listed once from its newest point. Store failures are
// recorded in rb.failed.
func (rb *reportBuilder) writeCerts(b *strings.Builder, targets []config.Target) {
	latest := map[string]certHost{}
	for _, t := range targets {
		if t.Type != config.TypeHTTP {
			continue
		}
		rb.latestCerts(t.Name, latest)
	}
	var due []certHost
	for _, c := range latest {
		c.days -= rb.now.Sub(c.at).Hours() / 24
		if c.days < certWarnDays {
			due = append(due, c)
		}
	}
	if len(due) == 0 {
		return
	}
	sort.Slice(due, func(i, j int) bool {
		if due[i].days != due[j].days {
			return due[i].days < due[j].days
		}
		return due[i].host < due[j].host
	})
	b.WriteString("\n🔒 인증서 만료\n")
	for _, c := range due {
		b.WriteString("- " + c.host + " " + certLeft(c.days) + "\n")
	}
}

// latestCerts merges target's latest certificate value per host into latest.
func (rb *reportBuilder) latestCerts(target string, latest map[string]certHost) {
	sets, err := rb.store.SeriesLabels(rb.ctx, target, domain.MetricTLSCertDaysLeft)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			rb.failed = append(rb.failed, target+" 인증서")
		}
		return
	}
	failed := false
	for _, l := range sets {
		host := l["host"]
		if host == "" {
			continue
		}
		pts, err := rb.store.MetricSeriesFor(rb.ctx, target, domain.MetricTLSCertDaysLeft, l, domain.GranRaw, rb.now.Add(-certLookback), rb.now)
		if err != nil {
			failed = failed || !errors.Is(err, domain.ErrNotFound)
			continue
		}
		for _, p := range pts {
			if c, ok := latest[host]; !ok || p.At.After(c.at) {
				latest[host] = certHost{host: host, days: p.Value, at: p.At}
			}
		}
	}
	if failed {
		rb.failed = append(rb.failed, target+" 인증서")
	}
}

// certLeft renders days left: "만료됨" once expired, "1일 미만 남음" under a
// day, else whole days ("12일 남음", rounded down).
func certLeft(days float64) string {
	switch {
	case days <= 0:
		return "만료됨"
	case days < 1:
		return "1일 미만 남음"
	default:
		return fmt.Sprintf("%d일 남음", int(math.Floor(days)))
	}
}

// writeItems writes one "- item" line per item.
func writeItems(b *strings.Builder, items []string) {
	for _, it := range items {
		b.WriteString("- " + it + "\n")
	}
}

// writeGaps lists the series without data and the failed lookups.
func (rb *reportBuilder) writeGaps(b *strings.Builder) {
	if len(rb.nodata) > 0 {
		b.WriteString("\n데이터 부족: " + strings.Join(rb.nodata, ", ") + "\n")
	}
	if len(rb.failed) > 0 {
		b.WriteString("조회 실패: " + strings.Join(rb.failed, ", ") + "\n")
	}
}

// forecastSpec is one exhaustion forecast of the report.
type forecastSpec struct {
	target, metric, label string
	limit                 float64
	rising                bool
	within                time.Duration // warn when the forecast reaches limit within this
}

// forecastSpecs returns the report's forecasts in order: the default disk
// check per host (limit 100%, horizon diskWarnWithin), overridden or extended
// by every trend rule (config.TrendRules; other kinds are ignored) with the
// rule's own limit, direction (rule.Rising) and Within horizon, the same
// inputs the real-time early warning uses.
func forecastSpecs(targets []config.Target, rules []config.Rule) []forecastSpec {
	type key struct{ target, metric string }
	idx := map[key]int{}
	var out []forecastSpec
	add := func(s forecastSpec) {
		k := key{s.target, s.metric}
		if i, ok := idx[k]; ok {
			out[i] = s
			return
		}
		idx[k] = len(out)
		out = append(out, s)
	}
	for _, t := range targets {
		if t.Type == config.TypeHost {
			add(forecastSpec{target: t.Name, metric: MetricDiskUsedPercent, label: diskLabel, limit: 100, rising: true, within: diskWarnWithin})
		}
	}
	for _, r := range config.TrendRules(rules) {
		within := rule.TrendWithin(r)
		label := r.Metric
		if r.Metric == MetricDiskUsedPercent {
			label = diskLabel
		}
		names := []string{r.Target}
		if r.Target == "*" {
			names = names[:0]
			for _, t := range targets {
				names = append(names, t.Name)
			}
		}
		for _, n := range names {
			add(forecastSpec{target: n, metric: r.Metric, label: label, limit: r.Value, rising: rule.Rising(r), within: within})
		}
	}
	return out
}

// maxReportSeries caps how many label sets (e.g. disk paths) of one metric are
// checked per target; the rest are counted in one "생략" line.
const maxReportSeries = 10

// labeledSeries is the data of one series (one label set) of a metric.
type labeledSeries struct {
	labels map[string]string
	pts    []domain.MetricPoint
}

// name renders the series for a report line: target plus, for a labelled
// series, its labels ("web[/data]" for a path label, else "web{k=v}").
func (ls labeledSeries) name(target string) string {
	switch {
	case len(ls.labels) == 0:
		return target
	case len(ls.labels) == 1 && ls.labels["path"] != "":
		return target + "[" + ls.labels["path"] + "]"
	default:
		return target + FormatLabels(ls.labels)
	}
}

// series returns every series of metric (one per label set, never merged)
// that has points in [from, now], in SeriesLabels order and capped at
// maxReportSeries. Missing data or store failures are recorded in the report
// and yield ok=false.
func (rb *reportBuilder) series(target, metric string, g domain.Granularity, from time.Time) ([]labeledSeries, bool) {
	label := target + " " + metric
	sets, err := rb.store.SeriesLabels(rb.ctx, target, metric)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			rb.nodata = append(rb.nodata, label)
		} else {
			rb.failed = append(rb.failed, label)
		}
		return nil, false
	}
	var out []labeledSeries
	skipped, anyErr := 0, false
	for _, l := range sets {
		pts, err := rb.store.MetricSeriesFor(rb.ctx, target, metric, l, g, from, rb.now)
		if err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				anyErr = true
			}
			continue
		}
		if len(pts) == 0 {
			continue
		}
		if len(out) == maxReportSeries {
			skipped++
			continue
		}
		out = append(out, labeledSeries{labels: l, pts: pts})
	}
	if len(out) == 0 {
		if anyErr {
			rb.failed = append(rb.failed, label)
		} else {
			rb.nodata = append(rb.nodata, label)
		}
		return nil, false
	}
	if skipped > 0 {
		rb.lines = append(rb.lines, reportLine{text: fmt.Sprintf("%s %s 외 %d개 시리즈 생략", target, metric, skipped)})
	}
	return out, true
}

// forecast predicts, per series, when the metric reaches the spec's limit.
func (rb *reportBuilder) forecast(s forecastSpec) {
	set, ok := rb.series(s.target, s.metric, domain.Gran1h, rb.now.Add(-trendLookback))
	if !ok {
		return
	}
	for _, ls := range set {
		rb.forecastOne(ls.name(s.target), ls.pts, s)
	}
}

// forecastOne renders one series: the current value and daily slope, and a
// warning when stats.Forecast (the model the real-time early warning uses)
// reaches the limit within the spec's horizon.
func (rb *reportBuilder) forecastOne(name string, pts []domain.MetricPoint, s forecastSpec) {
	cur := pts[len(pts)-1].Value
	unit := pctIfDisk(s.label)
	slope, fitted := SlopePerDay(pts)
	if !fitted {
		rb.lines = append(rb.lines, reportLine{text: fmt.Sprintf("%s %s %s%s (추세 데이터 부족)", name, s.label, FormatValue(cur, ""), unit)})
		return
	}
	if (s.rising && cur >= s.limit) || (!s.rising && cur <= s.limit) {
		rb.lines = append(rb.lines, reportLine{warn: true, text: fmt.Sprintf("%s %s %s%s — 이미 한계(%s) 도달", name, s.label, FormatValue(cur, ""), unit, FormatValue(s.limit, ""))})
		return
	}
	text := fmt.Sprintf("%s %s %s%s · 하루 %+.1f%s", name, s.label, FormatValue(cur, ""), unit, slope, pp(unit))
	if eta, ok := stats.Forecast(pts, s.limit, s.rising); ok && eta <= s.within {
		rb.lines = append(rb.lines, reportLine{warn: true, text: text + fmt.Sprintf(" → %s %s 도달 예상", FormatETA(eta), FormatValue(s.limit, "")+unit)})
		return
	}
	rb.lines = append(rb.lines, reportLine{text: text})
}

func (rb *reportBuilder) memoryTrend(target string) {
	set, ok := rb.series(target, MetricMemUsedPercent, domain.Gran1h, rb.now.Add(-trendLookback))
	if !ok {
		return
	}
	for _, ls := range set {
		name, pts := ls.name(target), ls.pts
		cur := pts[len(pts)-1].Value
		slope, fitted := SlopePerDay(pts)
		if !fitted {
			rb.lines = append(rb.lines, reportLine{text: fmt.Sprintf("%s 메모리 %s%% (추세 데이터 부족)", name, FormatValue(cur, ""))})
			continue
		}
		text := fmt.Sprintf("%s 메모리 %s%% · 하루 %+.1f%%p", name, FormatValue(cur, ""), slope)
		rb.lines = append(rb.lines, reportLine{warn: slope >= memWarnSlopePerDay, text: text + ternary(slope >= memWarnSlopePerDay, " (증가 추세)", "")})
	}
}

func (rb *reportBuilder) hikari(target string) {
	set, ok := rb.series(target, MetricHikariPending, domain.Gran5m, rb.now.Add(-24*time.Hour))
	if !ok {
		return
	}
	for _, ls := range set {
		name := ls.name(target)
		peak := 0.0
		for _, p := range ls.pts {
			peak = max(peak, p.Max, p.Value)
		}
		if peak > 0 {
			rb.lines = append(rb.lines, reportLine{warn: true, text: fmt.Sprintf("%s 커넥션 풀 대기 발생 (24h 최대 %s건)", name, FormatValue(peak, ""))})
			continue
		}
		rb.lines = append(rb.lines, reportLine{text: name + " 커넥션 풀 대기 없음"})
	}
}

func (rb *reportBuilder) redisTTL(target string) {
	set, ok := rb.series(target, MetricRedisNoTTLRatio, domain.GranRaw, rb.now.Add(-24*time.Hour))
	if !ok {
		return
	}
	for _, ls := range set {
		ratio := ls.pts[len(ls.pts)-1].Value
		text := fmt.Sprintf("%s TTL 없는 키 비율 %.0f%% (샘플 기준)", ls.name(target), ratio*100)
		rb.lines = append(rb.lines, reportLine{warn: ratio >= ttlWarnRatio, text: text})
	}
}

func (rb *reportBuilder) slowQueries(target string) {
	set, ok := rb.series(target, MetricMySQLSlowQueries, domain.Gran1h, rb.now.Add(-48*time.Hour))
	if !ok {
		return
	}
	mid := rb.now.Add(-24 * time.Hour)
	for _, ls := range set {
		name, pts := ls.name(target), ls.pts
		first, at24, last := pts[0], pts[0], pts[len(pts)-1]
		for _, p := range pts {
			if !p.At.After(mid) {
				at24 = p
			}
		}
		if !at24.At.After(first.At) || !last.At.After(at24.At) {
			rb.lines = append(rb.lines, reportLine{text: name + " 슬로우 쿼리 (비교 데이터 부족)"})
			continue
		}
		recent := last.Value - at24.Value
		prev := at24.Value - first.Value
		if recent < 0 || prev < 0 {
			rb.lines = append(rb.lines, reportLine{text: name + " 슬로우 쿼리 (카운터 리셋으로 비교 불가)"})
			continue
		}
		text := fmt.Sprintf("%s 슬로우 쿼리 24h %s건 (전일 %s건)", name, FormatValue(recent, ""), FormatValue(prev, ""))
		warn := recent >= max(prev*slowIncreaseFactor, prev+slowIncreaseMinimum)
		rb.lines = append(rb.lines, reportLine{warn: warn, text: text + ternary(warn, " — 증가", "")})
	}
}

// SlopePerDay fits a least-squares line through the points (any order) and
// returns the slope in value units per day. ok is false with fewer than 3
// points or a span shorter than 6h.
func SlopePerDay(pts []domain.MetricPoint) (float64, bool) {
	if len(pts) < minTrendPoints {
		return 0, false
	}
	first, last := pts[0].At, pts[0].At
	for _, p := range pts[1:] {
		if p.At.Before(first) {
			first = p.At
		}
		if p.At.After(last) {
			last = p.At
		}
	}
	if last.Sub(first) < minTrendSpan {
		return 0, false
	}
	slope, _, ok := stats.LinearFit(pts)
	if !ok {
		return 0, false
	}
	return slope * 86400, true
}

// FormatETA renders a forecast ETA in Korean ("곧", "약 40분 후",
// "약 5시간 후", "약 8일 후"); the early warning and the report share it.
func FormatETA(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "곧"
	case d < time.Hour:
		return fmt.Sprintf("약 %d분 후", int(math.Round(d.Minutes())))
	case d < 48*time.Hour:
		return fmt.Sprintf("약 %d시간 후", int(math.Round(d.Hours())))
	default:
		return fmt.Sprintf("약 %d일 후", int(math.Round(d.Hours()/24)))
	}
}

func pctIfDisk(label string) string {
	if label == diskLabel {
		return "%"
	}
	return ""
}

func pp(unit string) string {
	if unit == "%" {
		return "%p"
	}
	return ""
}

func ternary(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

// NextRun returns the next occurrence of "HH:MM" in loc strictly after now.
func NextRun(now time.Time, at string, loc *time.Location) (time.Time, error) {
	hh, mm, err := parseClock(at)
	if err != nil {
		return time.Time{}, err
	}
	if loc == nil {
		loc = time.Local
	}
	n := now.In(loc)
	next := time.Date(n.Year(), n.Month(), n.Day(), hh, mm, 0, 0, loc)
	if !next.After(n) {
		next = time.Date(n.Year(), n.Month(), n.Day()+1, hh, mm, 0, 0, loc)
	}
	return next, nil
}

func parseClock(at string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(at), ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid time of day %q (want HH:MM)", at)
	}
	hh, err1 := strconv.Atoi(parts[0])
	mm, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0, fmt.Errorf("invalid time of day %q (want HH:MM)", at)
	}
	return hh, mm, nil
}

// RunDaily calls fn every day at "HH:MM" in loc (nil = Local) until ctx is
// done. The caller resolves the timezone once (cmd/tersewatch does it at
// startup). An invalid time returns an error immediately, before any waiting.
// fn runs synchronously; a panic-free, bounded fn is expected.
func RunDaily(ctx context.Context, at string, loc *time.Location, fn func(ctx context.Context)) error {
	if loc == nil {
		loc = time.Local
	}
	if _, _, err := parseClock(at); err != nil {
		return err
	}
	for {
		next, err := NextRun(time.Now(), at, loc)
		if err != nil {
			return err
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		fn(ctx)
	}
}
