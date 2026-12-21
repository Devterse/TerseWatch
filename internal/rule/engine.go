// Package rule evaluates threshold rules against collected results and emits
// firing / resolved AlertEvents with `for` durations and dedupe.
//
// State machine per (rule, target, label set):
//
//	ok --cond true--> pending(since) --held >= For--> firing (ONE firing event)
//	pending --cond false--> ok (flap: pending is reset, nothing emitted)
//	firing --cond false--> ok (ONE resolved event, Since = firing start)
//
// Missing data (a result that does not contain the rule's metric for a key)
// neither advances nor resets a key: firing alerts stay firing and pending
// keys stay pending until the next observation of that metric. A pending key
// whose condition is observed true again after a gap is treated as having
// held continuously (the gap was not a false observation).
//
// Stale firing series: a firing series not observed for StaleAfter (1h)
// while its target is still reporting (a result for the target arrives and
// its latest liveness was not Up=false) is resolved with "no data" (its label
// set disappeared: a redirect now goes to another host, a disk path was
// unmounted, ...). The resolved event is the ordinary one; only its log
// Message says "no data". A target that is down (its latest liveness result
// is Up=false) never has its missing data treated as recovery, and neither
// does the down rule (domain.MetricUp) itself.
//
// Bounded state: only pending and firing series are kept (an ok observation
// deletes the series). A pending series not observed for more than StaleAfter
// (1h) is dropped, so label values that disappear (removed disk paths,
// containers, ...) do not accumulate. New pending series are not created once
// MaxSeries (10,000) series are tracked.
//
// Alert identity is domain.AlertKey(rule, target, labels): each label set
// (e.g. disk path=/ and path=/data) is an independent alert series and every
// emitted AlertEvent carries its Labels.
//
// All timing uses the injected clock, not metric timestamps.
package rule

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// Signal kinds.
const (
	SignalDown      = "down"
	SignalLogError  = "log_error"
	SignalThreshold = "threshold"
)

const (
	// StaleAfter is how long an unobserved pending series is kept, and how
	// long a firing series of a reporting target may go unobserved before it
	// is resolved with "no data".
	StaleAfter = time.Hour
	// MaxSeries caps the number of tracked (pending + firing) series.
	MaxSeries = 10000

	sweepEvery = time.Minute
)

type phase int

const (
	phasePending phase = iota + 1
	phaseFiring
)

type state struct {
	phase     phase
	pendingAt time.Time // condition first observed true
	firingAt  time.Time // firing event time
	lastSeen  time.Time // last observation of this series
	value     float64
	rule      config.Rule
	target    string
	labels    map[string]string
	stale     bool // resolved because it was not observed (message only)
}

// targetState is what the engine knows about a target's reporting.
type targetState struct {
	down       bool      // latest liveness result was Up=false
	staleCheck time.Time // last stale-series scan of this target
}

// Engine evaluates threshold rules. Safe for concurrent use.
type Engine struct {
	now   func() time.Time
	rules []config.Rule // threshold rules
	trend []config.Rule

	mu        sync.Mutex
	states    map[string]*state
	targets   map[string]*targetState
	lastSweep time.Time
}

// NewEngine builds an engine. Rules of kind "trend" are kept aside for the
// early-warning report (TrendRules) and never produce AlertEvents. A nil now
// uses time.Now.
func NewEngine(rules []config.Rule, now func() time.Time) *Engine {
	if now == nil {
		now = time.Now
	}
	e := &Engine{now: now, states: map[string]*state{}, targets: map[string]*targetState{}}
	e.trend = config.TrendRules(rules)
	for _, r := range rules {
		if !r.IsTrend() {
			e.rules = append(e.rules, r)
		}
	}
	return e
}

// TrendRules returns a copy of the trend (early-warning) rules.
func (e *Engine) TrendRules() []config.Rule {
	return append([]config.Rule(nil), e.trend...)
}

// Rising reports the direction a trend rule watches: true when the value
// grows towards r.Value (">", ">=" and any other op), false when it falls
// towards it ("<", "<="). It is the rising argument of stats.Forecast.
func Rising(r config.Rule) bool { return r.Op != "<" && r.Op != "<=" }

// DefaultTrendWithin is the warning horizon of a trend rule without Within.
// config defaults Within to the same 24h, so this is only a fallback for
// rules built in code; the real-time warning and the morning report share it
// through TrendWithin.
const DefaultTrendWithin = 24 * time.Hour

// TrendWithin returns the warning horizon of trend rule r: its Within, or
// DefaultTrendWithin when unset.
func TrendWithin(r config.Rule) time.Duration {
	if w := r.Within.D(); w > 0 {
		return w
	}
	return DefaultTrendWithin
}

// SignalFor returns the signal kind of a metric name.
func SignalFor(metric string) string {
	switch metric {
	case domain.MetricUp:
		return SignalDown
	case domain.MetricLogErrors:
		return SignalLogError
	default:
		return SignalThreshold
	}
}

type sample struct {
	target string
	labels map[string]string
	value  float64
}

// samples extracts the observations of rule r from result res.
func samples(r config.Rule, res domain.CollectResult) []sample {
	match := func(target string) bool { return r.Target == "*" || r.Target == target }
	if r.Metric == domain.MetricUp {
		if res.Up == nil || !match(res.Target) {
			return nil
		}
		v := 0.0
		if *res.Up {
			v = 1
		}
		return []sample{{target: res.Target, value: v}}
	}
	var out []sample
	for _, m := range res.Metrics {
		if m.Name != r.Metric || math.IsNaN(m.Value) || math.IsInf(m.Value, 0) {
			continue
		}
		target := m.Target
		if target == "" {
			target = res.Target
		}
		if !match(target) {
			continue
		}
		out = append(out, sample{target: target, labels: m.Labels, value: m.Value})
	}
	return out
}

func compare(op string, v, threshold float64) bool {
	switch op {
	case ">":
		return v > threshold
	case ">=":
		return v >= threshold
	case "<":
		return v < threshold
	case "<=":
		return v <= threshold
	case "==":
		return v == threshold
	case "!=":
		return v != threshold
	}
	return false
}

func labelString(l map[string]string) string {
	if len(l) == 0 {
		return ""
	}
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+l[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// Observe evaluates every threshold rule against r and returns the state
// transitions (firing / resolved) it caused, in deterministic order.
func (e *Engine) Observe(r domain.CollectResult) []domain.AlertEvent {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sweep(now)
	var out []domain.AlertEvent
	for _, rule := range e.rules {
		for _, smp := range samples(rule, r) {
			key := domain.AlertKey(rule.Name, smp.target, smp.labels)
			st := e.states[key]
			cond := compare(rule.Op, smp.value, rule.Value)
			if !cond {
				if st != nil && st.phase == phaseFiring {
					st.value = smp.value
					out = append(out, e.event(domain.AlertResolved, st, st.firingAt, now))
				}
				delete(e.states, key)
				continue
			}
			if st == nil {
				if len(e.states) >= MaxSeries {
					continue // bounded memory: refuse new series
				}
				st = &state{phase: phasePending, pendingAt: now, rule: rule, target: smp.target, labels: copyLabels(smp.labels)}
				e.states[key] = st
			}
			st.value = smp.value
			st.lastSeen = now
			if st.phase == phasePending && now.Sub(st.pendingAt) >= rule.For.D() {
				st.phase = phaseFiring
				st.firingAt = now
				out = append(out, e.event(domain.AlertFiring, st, st.pendingAt, now))
			}
		}
	}
	return append(out, e.resolveStale(r, now)...)
}

// resolveStale resolves the firing series of r's target that have not been
// observed for StaleAfter, when r shows the target is still reporting: r is
// not a down result and the target's latest liveness was not Up=false. The
// scan runs at most every sweepEvery per target. Must be called with e.mu
// held.
func (e *Engine) resolveStale(r domain.CollectResult, now time.Time) []domain.AlertEvent {
	if r.Target == "" {
		return nil
	}
	ts := e.targets[r.Target]
	if ts == nil {
		ts = &targetState{}
		e.targets[r.Target] = ts
	}
	if r.Up != nil {
		ts.down = !*r.Up
	}
	if ts.down || now.Sub(ts.staleCheck) < sweepEvery {
		return nil
	}
	ts.staleCheck = now
	var keys []string
	for k, st := range e.states {
		if st.phase == phaseFiring && st.target == r.Target && st.rule.Metric != domain.MetricUp && now.Sub(st.lastSeen) >= StaleAfter {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]domain.AlertEvent, 0, len(keys))
	for _, k := range keys {
		st := e.states[k]
		st.stale = true
		out = append(out, e.event(domain.AlertResolved, st, st.firingAt, now))
		delete(e.states, k)
	}
	return out
}

// sweep drops pending series not observed for more than StaleAfter. Must be
// called with e.mu held.
func (e *Engine) sweep(now time.Time) {
	if now.Sub(e.lastSweep) < sweepEvery {
		return
	}
	e.lastSweep = now
	for k, st := range e.states {
		if st.phase == phasePending && now.Sub(st.lastSeen) > StaleAfter {
			delete(e.states, k)
		}
	}
}

// ActiveAlerts returns the currently firing alerts (with their latest
// observed value), sorted by rule, target and labels.
func (e *Engine) ActiveAlerts() []domain.AlertEvent {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	keys := make([]string, 0, len(e.states))
	for k, st := range e.states {
		if st.phase == phaseFiring {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]domain.AlertEvent, 0, len(keys))
	for _, k := range keys {
		st := e.states[k]
		ev := e.event(domain.AlertFiring, st, st.pendingAt, now)
		out = append(out, ev)
	}
	return out
}

func (e *Engine) event(s domain.AlertState, st *state, since, at time.Time) domain.AlertEvent {
	r := st.rule
	ev := domain.AlertEvent{
		State:     s,
		Rule:      r.Name,
		Target:    st.target,
		Signal:    SignalFor(r.Metric),
		Metric:    r.Metric,
		Value:     st.value,
		Threshold: r.Value,
		Op:        r.Op,
		Severity:  domain.Severity(r.Severity),
		Labels:    copyLabels(st.labels),
		Since:     since,
		At:        at,
	}
	if ev.Severity == "" {
		ev.Severity = domain.SeverityCritical
	}
	ev.NoData = ev.State == domain.AlertResolved && st.stale
	ev.Message = message(ev, st.labels, r.For.D(), st.stale)
	return ev
}

func message(ev domain.AlertEvent, labels map[string]string, forD time.Duration, stale bool) string {
	subject := ev.Target + labelString(labels)
	var cond string
	switch ev.Signal {
	case SignalDown:
		cond = "down"
		if ev.State == domain.AlertResolved {
			cond = "up again"
		}
	default:
		cond = fmt.Sprintf("%s %s %s %s", ev.Metric, formatValue(ev.Value), ev.Op, formatValue(ev.Threshold))
	}
	if ev.State == domain.AlertResolved && stale {
		return fmt.Sprintf("[resolved] %s on %s: no data for %s (after %s)", ev.Rule, subject, StaleAfter, ev.At.Sub(ev.Since).Round(time.Second))
	}
	if ev.State == domain.AlertResolved {
		return fmt.Sprintf("[resolved] %s on %s: %s (after %s)", ev.Rule, subject, cond, ev.At.Sub(ev.Since).Round(time.Second))
	}
	msg := fmt.Sprintf("[%s] %s on %s: %s", ev.Severity, ev.Rule, subject, cond)
	if forD > 0 {
		msg += " for " + forD.String()
	}
	return msg
}

func formatValue(v float64) string {
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}

func copyLabels(l map[string]string) map[string]string {
	if len(l) == 0 {
		return nil
	}
	out := make(map[string]string, len(l))
	for k, v := range l {
		out[k] = v
	}
	return out
}
