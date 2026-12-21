// Package warning sends real-time early warnings for trend rules
// (kind: trend): every Every it forecasts each rule's metric on each
// matching target from the last 6h and, when the forecast reaches the rule's
// value within rule.Within, sends one domain.MsgWarning, then suppresses the
// same rule+target+labels for Cooldown.
//
// Forecasts are per series: each label set of the metric (e.g. each disk
// path, from Store.SeriesLabels) is forecast on its own with
// Store.MetricSeriesFor, at most MaxSeries per rule+target, and the
// suppression key is domain.AlertKey(rule, target, labels). The cooldown is
// persisted with Store.LastNotified/SetLastNotified so a restart does not
// resend a warning; an in-memory map backs it when the store fails. Nothing
// is sent while data is insufficient (fewer than MinPoints points or no
// usable trend). Store and notifier failures are logged and never stop the
// loop; warnings are dropped (not queued, not marked) while alerts are muted.
package warning

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/rule"
	"github.com/Devterse/TerseWatch/internal/stats"
)

const (
	// DefaultEvery is the default check period.
	DefaultEvery = 15 * time.Minute
	// DefaultCooldown is the default suppression after a warning.
	DefaultCooldown = 6 * time.Hour
	// Lookback is the forecast window.
	Lookback = 6 * time.Hour
	// MinPoints is the minimum number of points needed to forecast.
	MinPoints = 6
	// MaxSeries caps the label sets forecast per rule+target each round.
	MaxSeries = 20

	storeTimeout = 10 * time.Second
	sendTimeout  = 15 * time.Second
)

// Store is the part of the metric store the Checker uses;
// *storage.SQLite satisfies it.
type Store interface {
	LatestMetrics(ctx context.Context, target string) ([]domain.Metric, error)
	SeriesLabels(ctx context.Context, target, metric string) ([]map[string]string, error)
	MetricSeriesFor(ctx context.Context, target, metric string, labels map[string]string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error)
	LastNotified(ctx context.Context, key string) (time.Time, error)
	SetLastNotified(ctx context.Context, key string, at time.Time) error
}

// Deps are the Checker's dependencies.
type Deps struct {
	Store    Store
	Notifier domain.Notifier
	Rules    []config.Rule   // trend rules; other kinds are ignored
	Targets  []config.Target // used to expand Target "*"
	Mute     *notify.Mute    // nil = never muted
	Now      func() time.Time
	Logger   *slog.Logger
	Every    time.Duration // default DefaultEvery
	Cooldown time.Duration // default DefaultCooldown
}

// Checker evaluates trend rules periodically. Check is safe for concurrent
// use but is normally only called by Run.
type Checker struct {
	d Deps

	mu     sync.Mutex
	sent   map[string]time.Time // alert key -> last warning sent (fallback/cache)
	capped map[string]bool      // rule+target keys already logged as capped
}

// New returns a Checker with defaults applied.
func New(d Deps) *Checker {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if d.Every <= 0 {
		d.Every = DefaultEvery
	}
	if d.Cooldown <= 0 {
		d.Cooldown = DefaultCooldown
	}
	d.Rules = config.TrendRules(d.Rules)
	return &Checker{d: d, sent: map[string]time.Time{}, capped: map[string]bool{}}
}

// Run checks every Every until ctx is done. It returns nil on cancellation.
func (c *Checker) Run(ctx context.Context) error {
	if len(c.d.Rules) == 0 {
		<-ctx.Done()
		return nil
	}
	t := time.NewTicker(c.d.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			c.Check(ctx)
		}
	}
}

// Check runs one evaluation round over every trend rule and target.
func (c *Checker) Check(ctx context.Context) {
	now := c.d.Now()
	c.prune(now)
	latest := map[string][]domain.Metric{} // per-round LatestMetrics cache
	for _, r := range c.d.Rules {
		for _, tgt := range c.targetsFor(r) {
			if ctx.Err() != nil {
				return
			}
			c.checkOne(ctx, r, tgt, now, latest)
		}
	}
}

func (c *Checker) targetsFor(r config.Rule) []string {
	if r.Target != "*" {
		return []string{r.Target}
	}
	out := make([]string, 0, len(c.d.Targets))
	for _, t := range c.d.Targets {
		out = append(out, t.Name)
	}
	return out
}

func (c *Checker) checkOne(ctx context.Context, r config.Rule, target string, now time.Time, cache map[string][]domain.Metric) {
	metrics, ok := cache[target]
	if !ok {
		var err error
		metrics, err = c.latest(ctx, target)
		if err != nil {
			c.d.Logger.Warn("early warning: latest metrics", "rule", r.Name, "target", target, "err", err)
			return
		}
		cache[target] = metrics
	}
	unit, has := findMetric(metrics, r.Metric)
	if !has {
		return // target does not report this metric
	}
	sets, err := c.labelSets(ctx, target, r.Metric)
	if err != nil {
		c.d.Logger.Warn("early warning: series labels", "rule", r.Name, "target", target, "metric", r.Metric, "err", err)
		return
	}
	if len(sets) > MaxSeries {
		ck := domain.AlertKey(r.Name, target, nil)
		c.mu.Lock()
		first := !c.capped[ck]
		c.capped[ck] = true
		c.mu.Unlock()
		if first {
			c.d.Logger.Warn("early warning: too many series, checking the first ones only",
				"rule", r.Name, "target", target, "metric", r.Metric, "series", len(sets), "max", MaxSeries)
		}
		sets = sets[:MaxSeries]
	}
	for _, labels := range sets {
		if ctx.Err() != nil {
			return
		}
		c.checkSeries(ctx, r, target, unit, labels, now)
	}
}

// labelSets returns the metric's label sets; a metric reported without any
// stored label set is checked as the single unlabelled series.
func (c *Checker) labelSets(ctx context.Context, target, metric string) ([]map[string]string, error) {
	sctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	sets, err := c.d.Store.SeriesLabels(sctx, target, metric)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, fmt.Errorf("series labels %s/%s: %w", target, metric, err)
	}
	if len(sets) == 0 {
		return []map[string]string{nil}, nil
	}
	return sets, nil
}

func (c *Checker) checkSeries(ctx context.Context, r config.Rule, target, unit string, labels map[string]string, now time.Time) {
	key := domain.AlertKey(r.Name, target, labels)
	series := notify.FormatLabels(labels)
	if c.cooling(ctx, key, now) {
		return
	}
	pts, err := c.series(ctx, target, r.Metric, labels, now)
	if err != nil {
		c.d.Logger.Warn("early warning: metric series", "rule", r.Name, "target", target, "metric", r.Metric, "labels", series, "err", err)
		return
	}
	if len(pts) < MinPoints {
		return
	}
	eta, ok := stats.Forecast(pts, r.Value, rule.Rising(r))
	if !ok {
		return
	}
	within := rule.TrendWithin(r)
	if eta > within {
		return
	}
	if c.d.Mute.SuppressesFor(domain.MsgWarning, target) {
		c.d.Logger.Info("early warning muted", "rule", r.Name, "target", target, "labels", series)
		return
	}

	cur := latestPoint(pts).Value
	msg := domain.AlertMessage{Kind: domain.MsgWarning, Text: Message(r, target, labels, unit, cur, eta)}
	sctx, cancel := context.WithTimeout(ctx, sendTimeout)
	err = c.d.Notifier.Send(sctx, msg)
	cancel()
	if err != nil {
		c.d.Logger.Warn("early warning: send", "rule", r.Name, "target", target, "labels", series, "err", err)
		return // retried next round
	}
	c.mark(ctx, key, now)
	c.d.Logger.Info("early warning sent", "rule", r.Name, "target", target, "labels", series, "eta", eta)
}

// cooling reports whether key was warned within Cooldown. The in-memory map
// (this process's sends) is checked first; otherwise the persisted mark is
// read so the cooldown survives restarts. A store error falls back to the
// in-memory answer for this round.
func (c *Checker) cooling(ctx context.Context, key string, now time.Time) bool {
	c.mu.Lock()
	last, ok := c.sent[key]
	c.mu.Unlock()
	if ok && now.Sub(last) < c.d.Cooldown {
		return true
	}
	sctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	at, err := c.d.Store.LastNotified(sctx, key)
	if err != nil {
		c.d.Logger.Warn("early warning: read cooldown, using in-memory state", "key", printableKey(key), "err", err)
		return false
	}
	return !at.IsZero() && now.Sub(at) < c.d.Cooldown
}

// mark records a successful send in memory and in the store; a store error
// is logged and the in-memory mark still suppresses resends in this process.
func (c *Checker) mark(ctx context.Context, key string, now time.Time) {
	c.mu.Lock()
	c.sent[key] = now
	c.mu.Unlock()
	sctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	if err := c.d.Store.SetLastNotified(sctx, key, now); err != nil {
		c.d.Logger.Warn("early warning: persist cooldown", "key", printableKey(key), "err", err)
	}
}

// printableKey replaces AlertKey's NUL separators for logging.
func printableKey(k string) string { return strings.ReplaceAll(k, "\x00", "/") }

// prune keeps the cooldown map bounded to entries still cooling down.
func (c *Checker) prune(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, at := range c.sent {
		if now.Sub(at) >= c.d.Cooldown {
			delete(c.sent, k)
		}
	}
}

func (c *Checker) latest(ctx context.Context, target string) ([]domain.Metric, error) {
	sctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	m, err := c.d.Store.LatestMetrics(sctx, target)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("latest metrics %s: %w", target, err)
	}
	return m, nil
}

// series returns the last Lookback of one series of metric at 5m granularity, falling back
// to raw points when the rollup has fewer than MinPoints.
func (c *Checker) series(ctx context.Context, target, metric string, labels map[string]string, now time.Time) ([]domain.MetricPoint, error) {
	from := now.Add(-Lookback)
	get := func(g domain.Granularity) ([]domain.MetricPoint, error) {
		sctx, cancel := context.WithTimeout(ctx, storeTimeout)
		defer cancel()
		pts, err := c.d.Store.MetricSeriesFor(sctx, target, metric, labels, g, from, now)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s series %s/%s: %w", g, target, metric, err)
		}
		return pts, nil
	}
	pts, err := get(domain.Gran5m)
	if err == nil && len(pts) >= MinPoints {
		return pts, nil
	}
	raw, rawErr := get(domain.GranRaw)
	if rawErr != nil {
		return nil, errors.Join(err, rawErr)
	}
	if len(raw) >= len(pts) {
		return raw, nil
	}
	return pts, nil
}

func findMetric(ms []domain.Metric, name string) (unit string, ok bool) {
	for _, m := range ms {
		if m.Name == name {
			return m.Unit, true
		}
	}
	return "", false
}

func latestPoint(pts []domain.MetricPoint) domain.MetricPoint {
	l := pts[0]
	for _, p := range pts[1:] {
		if p.At.After(l.At) {
			l = p
		}
	}
	return l
}

// Message renders the Korean warning text, e.g.
// "⚠️ 조기 경보: host 디스크 사용률{path=/data} 91% → 약 5시간 후 100% 도달 예상 (규칙 disk_trend)".
// The series labels follow the metric name and are omitted when empty.
func Message(r config.Rule, target string, labels map[string]string, unit string, current float64, eta time.Duration) string {
	label := r.Metric
	if r.Metric == notify.MetricDiskUsedPercent {
		label = "디스크 사용률"
		if unit == "" {
			unit = "%"
		}
	}
	label += notify.FormatLabels(labels)
	return fmt.Sprintf("⚠️ 조기 경보: %s %s %s → %s %s 도달 예상 (규칙 %s)",
		target, label, notify.FormatValue(current, unit), notify.FormatETA(eta), notify.FormatValue(r.Value, unit), r.Name)
}
