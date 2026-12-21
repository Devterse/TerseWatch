package incident

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

// EvidenceSnapshotError marks a Snapshotter that failed or timed out. The
// summary never contains the raw error text (it may carry DSNs/hosts).
const EvidenceSnapshotError domain.EvidenceKind = "snapshot_error"

const (
	maxKeyMetrics     = 3
	maxLogsPerTarget  = 5
	logFetchLimit     = 50
	maxLogSummary     = 300
	maxSnapshotSumLen = 600
	// maxSeriesPerKeyMetric caps the labelled series of one root-cause key
	// metric that get their own baseline (e.g. disk path=/ and path=/data).
	maxSeriesPerKeyMetric = 3
)

// keyMetricHints ranks metric names worth a baseline for the root cause
// target (substring match, earlier = more important).
func keyMetricHints() []string {
	return []string{
		"used_percent", "connections", "threads_running", "p95", "p99",
		"latency", "response_time", "pending", "evicted", "cpu.percent", "load",
	}
}

// BuildContext assembles the frozen analysis context for inc: volatile
// snapshots of the root cause and impacted targets (parallel, bounded by the
// snapshot timeout), recent changes within ChangeLookback, baselines of the
// fired metrics and a few key metrics of the root cause, similar past
// incidents, the metric window before detection and recent error logs.
// Evidence items get IDs E1..En ordered by priority.
//
// Individual failures (store queries, snapshotters) are logged / recorded as
// evidence and never fail the call; only an already-cancelled ctx does.
func (m *Manager) BuildContext(ctx context.Context, inc domain.Incident) (domain.IncidentContext, error) {
	ic, _, err := m.buildContext(ctx, inc, nil)
	return ic, err
}

// buildContext is BuildContext that reuses the snapshot evidence already
// captured for some targets (reuse, by target) instead of snapshotting them
// again: volatile evidence from detection time is kept and the monitored
// targets are not queried twice. It also returns the snapshot evidence per
// target so a later rebuild can reuse it.
func (m *Manager) buildContext(ctx context.Context, inc domain.Incident, reuse map[string][]domain.EvidenceItem) (domain.IncidentContext, map[string][]domain.EvidenceItem, error) {
	if err := ctx.Err(); err != nil {
		return domain.IncidentContext{}, nil, fmt.Errorf("build context #%d: %w", inc.ID, err)
	}
	now := m.now()
	involved := involvedTargets(inc)
	topo := m.topology(involved)
	c := m.collect(ctx, inc, involved, now, reuse)
	ev, snaps := assembleEvidence(inc, topo, involved, c, now)
	return domain.IncidentContext{
		Incident:  inc,
		Topology:  topo,
		Changes:   c.changes,
		Baselines: c.baselines,
		Similar:   c.similar,
		Evidence:  ev,
		CreatedAt: now,
	}, snaps, nil
}

// collected is the raw material of an analysis context, gathered by collect.
type collected struct {
	snaps     map[string][]domain.EvidenceItem // snapshot evidence (or its error item) by target
	changes   []domain.ChangeEvent             // newest first
	baselines []domain.Baseline
	similar   []domain.SimilarIncident
	windows   []domain.EvidenceItem            // metric window before detection
	logs      map[string][]domain.EvidenceItem // error-log evidence by target
}

// collect gathers every evidence source for inc in parallel: snapshots of
// the involved targets (reused ones are not taken again), recent changes,
// baselines, similar incidents, the metric window and error logs. Each
// source has its own timeout; failures are logged and leave the source
// empty (a failed snapshot becomes a snapshot_error item). Late collectors
// (e.g. a Snapshotter ignoring ctx) are abandoned after
// max(SnapshotTimeout, StoreTimeout)+250ms so they can never block alerting.
func (m *Manager) collect(ctx context.Context, inc domain.Incident, involved []string, now time.Time, reuse map[string][]domain.EvidenceItem) collected {
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		closed bool
		c      = collected{snaps: map[string][]domain.EvidenceItem{}, logs: map[string][]domain.EvidenceItem{}}
	)
	// run starts f with its own timeout; f's result is applied with set
	// unless the build was abandoned.
	run := func(timeout time.Duration, f func(context.Context) func(*collected)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fc, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			set := f(fc)
			if set == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if !closed {
				set(&c)
			}
		}()
	}

	snapshotters := map[string]domain.Snapshotter{}
	for _, t := range involved {
		if snap, ok := m.d.Snapshotters[t]; ok && snap != nil {
			snapshotters[t] = snap
		}
	}
	// Reused snapshots are filled in before any collector goroutine starts.
	for t := range snapshotters {
		if prev, ok := reuse[t]; ok {
			c.snaps[t] = cloneItems(prev)
		}
	}
	for _, t := range involved {
		snap, ok := snapshotters[t]
		if _, reused := reuse[t]; !ok || reused {
			continue
		}
		run(m.d.SnapshotTimeout, func(fc context.Context) func(*collected) {
			items := m.snapshot(fc, t, snap)
			return func(c *collected) { c.snaps[t] = items }
		})
	}

	run(m.d.StoreTimeout, func(fc context.Context) func(*collected) {
		ch, err := m.d.Store.ChangesBetween(fc, involved, now.Add(-m.d.Config.ChangeLookback.D()), now)
		if err != nil {
			m.log.Warn("incident context: changes query failed", "incident", inc.ID, "err", err)
			return nil
		}
		sort.SliceStable(ch, func(i, j int) bool { return ch[i].At.After(ch[j].At) })
		return func(c *collected) { c.changes = ch }
	})

	run(m.d.StoreTimeout, func(fc context.Context) func(*collected) {
		bl := m.baselines(fc, inc, now)
		return func(c *collected) { c.baselines = bl }
	})

	if m.d.Config.SimilarLimit > 0 {
		run(m.d.StoreTimeout, func(fc context.Context) func(*collected) {
			s, err := m.d.Store.SimilarIncidents(fc, inc.Signature, inc.ID, m.d.Config.SimilarLimit)
			if err != nil {
				m.log.Warn("incident context: similar incidents query failed", "incident", inc.ID, "err", err)
				return nil
			}
			return func(c *collected) { c.similar = s }
		})
	}

	run(m.d.StoreTimeout, func(fc context.Context) func(*collected) {
		w := m.metricWindows(fc, inc, now.Add(-m.d.Config.MetricWindow.D()), now, false)
		return func(c *collected) { c.windows = w }
	})

	for _, t := range involved {
		run(m.d.StoreTimeout, func(fc context.Context) func(*collected) {
			items := m.recentLogs(fc, t, now)
			return func(c *collected) { c.logs[t] = items }
		})
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	bound := time.NewTimer(max(m.d.SnapshotTimeout, m.d.StoreTimeout) + 250*time.Millisecond)
	select {
	case <-done:
	case <-bound.C:
		m.log.Warn("incident context: abandoning late evidence collectors", "incident", inc.ID)
	}
	bound.Stop()
	mu.Lock()
	defer mu.Unlock()
	closed = true
	for t := range snapshotters {
		if _, ok := c.snaps[t]; !ok {
			c.snaps[t] = []domain.EvidenceItem{snapErrItem(t, "시간 초과")}
		}
	}
	return c
}

// assembleEvidence turns the collected material into the numbered evidence
// list: rule firings and topology, changes, baselines, metric windows,
// similar incidents, snapshots (in involved order) and error logs, stably
// ordered by priority and numbered E1..En. It also returns the successful
// snapshot evidence by target for reuse by a later rebuild (failed snapshots
// are left out so a rebuild retries them). Pure: no I/O, no clock.
func assembleEvidence(inc domain.Incident, topo []domain.TopologyEdge, involved []string, col collected, now time.Time) ([]domain.EvidenceItem, map[string][]domain.EvidenceItem) {
	var ev []domain.EvidenceItem
	for _, a := range inc.Alerts {
		s := notify.FormatAlert(a)
		if a.Message != "" && !strings.Contains(s, a.Message) {
			s += " — " + a.Message
		}
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceRule, Target: a.Target, Summary: s, Priority: domain.PriorityRule})
	}
	if s := topologySummary(inc, topo); s != "" {
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceTopology, Target: inc.RootCause, Summary: s, Priority: domain.PriorityRule})
	}
	for _, c := range col.changes {
		ev = append(ev, domain.EvidenceItem{
			Kind:     domain.EvidenceChange,
			Target:   c.Target,
			Summary:  fmt.Sprintf("%s (%s, %s)", notify.DescribeChange(c), c.At.Format(time.RFC3339), notify.RelTime(c.At, now)),
			Priority: domain.PriorityChange,
		})
	}
	for _, b := range col.baselines {
		ev = append(ev, domain.EvidenceItem{Kind: domain.EvidenceBaseline, Target: b.Target, Summary: notify.FormatBaseline(b), Priority: domain.PriorityBaseline})
	}
	ev = append(ev, col.windows...)
	for _, s := range col.similar {
		ev = append(ev, domain.EvidenceItem{
			Kind:     domain.EvidenceSimilarIncident,
			Target:   inc.RootCause,
			Summary:  notify.FormatSimilar(s) + " (" + s.StartedAt.Format("2006-01-02 15:04") + ")",
			Priority: domain.PrioritySimilar,
		})
	}
	snaps := map[string][]domain.EvidenceItem{}
	for _, t := range involved {
		items, ok := col.snaps[t]
		if !ok {
			continue
		}
		ev = append(ev, items...)
		if !hasSnapshotError(items) {
			snaps[t] = cloneItems(items) // failed snapshots are retried by a rebuild
		}
	}
	for _, t := range involved {
		ev = append(ev, col.logs[t]...)
	}
	sort.SliceStable(ev, func(i, j int) bool { return ev[i].Priority < ev[j].Priority })
	for i := range ev {
		ev[i].ID = fmt.Sprintf("E%d", i+1)
	}
	return ev, snaps
}

func hasSnapshotError(items []domain.EvidenceItem) bool {
	for _, it := range items {
		if it.Kind == EvidenceSnapshotError {
			return true
		}
	}
	return false
}

func cloneItems(items []domain.EvidenceItem) []domain.EvidenceItem {
	out := make([]domain.EvidenceItem, len(items))
	for i, it := range items {
		it.ID = ""
		out[i] = it
	}
	return out
}

// appendEvidence returns ic with items appended after the existing evidence,
// numbered after the last existing ID so IDs already shown or cited stay
// valid.
func appendEvidence(ic domain.IncidentContext, items []domain.EvidenceItem) domain.IncidentContext {
	ev := make([]domain.EvidenceItem, 0, len(ic.Evidence)+len(items))
	ev = append(ev, ic.Evidence...)
	for _, it := range items {
		it.ID = fmt.Sprintf("E%d", len(ev)+1)
		ev = append(ev, it)
	}
	ic.Evidence = ev
	return ic
}

func (m *Manager) snapshot(ctx context.Context, target string, s domain.Snapshotter) (items []domain.EvidenceItem) {
	defer func() {
		if r := recover(); r != nil {
			m.log.Error("snapshotter panicked", "target", target)
			items = []domain.EvidenceItem{snapErrItem(target, "내부 오류")}
		}
	}()
	evd, err := s.Snapshot(ctx)
	if err != nil {
		reason := "오류"
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			reason = "시간 초과"
		}
		m.log.Warn("evidence snapshot failed", "target", target, "err", err)
		return []domain.EvidenceItem{snapErrItem(target, reason)}
	}
	for _, it := range evd.Items {
		it.ID = ""
		if it.Target == "" {
			it.Target = target
		}
		if it.Priority == 0 && it.Kind != domain.EvidenceRule {
			it.Priority = defaultPriority(it.Kind)
		}
		it.Summary = textutil.Truncate(it.Summary, maxSnapshotSumLen)
		items = append(items, it)
	}
	return items
}

func snapErrItem(target, reason string) domain.EvidenceItem {
	return domain.EvidenceItem{
		Kind:     EvidenceSnapshotError,
		Target:   target,
		Summary:  fmt.Sprintf("%s 증거 스냅샷 실패: %s", target, reason),
		Priority: domain.PriorityOther,
	}
}

func defaultPriority(k domain.EvidenceKind) int {
	switch k {
	case domain.EvidenceChange:
		return domain.PriorityChange
	case domain.EvidenceBaseline, domain.EvidenceMetric:
		return domain.PriorityBaseline
	case domain.EvidenceSimilarIncident:
		return domain.PrioritySimilar
	case domain.EvidenceLock, domain.EvidenceQuery:
		return domain.PriorityLockOrQ
	case domain.EvidenceLog:
		return domain.PriorityLog
	default:
		return domain.PriorityOther
	}
}

// baselines for every fired metric (the exact series of the firing alert,
// by its labels), then up to maxKeyMetrics key metrics of the root cause
// picked from its latest metrics; a labelled key metric gets one baseline per
// series (at most maxSeriesPerKeyMetric) rather than a merged one.
func (m *Manager) baselines(ctx context.Context, inc domain.Incident, now time.Time) []domain.Baseline {
	seen := map[string]bool{}
	var out []domain.Baseline
	get := func(target, metric string, labels map[string]string) bool {
		k := seriesKey(target, metric, labels)
		if seen[k] || metric == "" || metric == domain.MetricUp {
			return false
		}
		seen[k] = true
		b, err := m.d.Store.Baseline(ctx, target, metric, labels, now)
		if err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				m.log.Warn("incident context: baseline query failed", "target", target, "metric", metric, "err", err)
			}
			return false
		}
		if b.Target == "" {
			b.Target = target
		}
		if b.Metric == "" {
			b.Metric = metric
		}
		if b.Labels == nil && len(labels) > 0 {
			b.Labels = maps.Clone(labels)
		}
		out = append(out, b)
		return true
	}
	for _, a := range inc.Alerts {
		get(a.Target, a.Metric, a.Labels)
	}
	latest, err := m.d.Store.LatestMetrics(ctx, inc.RootCause)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			m.log.Warn("incident context: latest metrics query failed", "target", inc.RootCause, "err", err)
		}
		return out
	}
	var names []string
	for _, lm := range latest {
		if !slices.Contains(names, lm.Name) {
			names = append(names, lm.Name)
		}
	}
	added := 0
	tried := map[string]bool{}
	for _, hint := range keyMetricHints() {
		for _, name := range names {
			if added >= maxKeyMetrics {
				return out
			}
			if tried[name] || !strings.Contains(name, hint) {
				continue
			}
			tried[name] = true
			sets, err := m.d.Store.SeriesLabels(ctx, inc.RootCause, name)
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				m.log.Warn("incident context: series labels query failed", "target", inc.RootCause, "metric", name, "err", err)
			}
			if len(sets) == 0 {
				sets = []map[string]string{nil}
			}
			got := false
			for i, ls := range sets {
				if i >= maxSeriesPerKeyMetric {
					break
				}
				if get(inc.RootCause, name, ls) {
					got = true
				}
			}
			if got {
				added++
			}
		}
	}
	return out
}

// seriesKey identifies one series (target, metric, exact label set).
func seriesKey(target, metric string, labels map[string]string) string {
	return target + "\x00" + metric + "\x00" + notify.FormatLabels(labels)
}

// metricWindows summarises the raw series of each fired metric (the alert's
// exact series when it is labelled) over [from, to]. post marks the window
// after detection (wording only).
func (m *Manager) metricWindows(ctx context.Context, inc domain.Incident, from, to time.Time, post bool) []domain.EvidenceItem {
	win := to.Sub(from)
	if win <= 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []domain.EvidenceItem
	for _, a := range inc.Alerts {
		k := seriesKey(a.Target, a.Metric, a.Labels)
		if a.Metric == "" || a.Metric == domain.MetricUp || seen[k] {
			continue
		}
		seen[k] = true
		var (
			pts []domain.MetricPoint
			err error
		)
		if len(a.Labels) > 0 {
			pts, err = m.d.Store.MetricSeriesFor(ctx, a.Target, a.Metric, a.Labels, domain.GranRaw, from, to)
		} else {
			pts, err = m.d.Store.MetricSeries(ctx, a.Target, a.Metric, domain.GranRaw, from, to)
		}
		if err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				m.log.Warn("incident context: metric window query failed", "target", a.Target, "metric", a.Metric, "err", err)
			}
			continue
		}
		if len(pts) == 0 {
			continue
		}
		lo, hi, sum := pts[0].Value, pts[0].Value, 0.0
		for _, p := range pts {
			lo = min(lo, p.Value)
			hi = max(hi, p.Value)
			sum += p.Value
		}
		name := a.Metric + notify.FormatLabels(a.Labels)
		span := "최근 " + notify.FormatDuration(win)
		if post {
			span = "탐지 후 " + notify.FormatDuration(win)
		}
		out = append(out, domain.EvidenceItem{
			Kind:   domain.EvidenceMetric,
			Target: a.Target,
			Summary: fmt.Sprintf("%s %s %s: %s→%s (min %s / avg %s / max %s, n=%d)",
				a.Target, name, span,
				notify.FormatValue(pts[0].Value, ""), notify.FormatValue(pts[len(pts)-1].Value, ""),
				notify.FormatValue(lo, ""), notify.FormatValue(sum/float64(len(pts)), ""), notify.FormatValue(hi, ""), len(pts)),
			Priority: domain.PriorityBaseline,
		})
	}
	return out
}

// recentLogs returns error-log evidence for target, de-duplicated by
// template, most frequent first.
func (m *Manager) recentLogs(ctx context.Context, target string, now time.Time) []domain.EvidenceItem {
	since := now.Add(-max(m.d.Config.MetricWindow.D(), 10*time.Minute))
	logs, err := m.d.Store.RecentLogs(ctx, target, since, logFetchLimit)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			m.log.Warn("incident context: recent logs query failed", "target", target, "err", err)
		}
		return nil
	}
	type group struct {
		count int
		last  domain.LogEvent
	}
	groups := map[string]*group{}
	var keys []string
	for _, l := range logs {
		k := l.Template
		if k == "" {
			k = l.Message
		}
		g, ok := groups[k]
		if !ok {
			g = &group{}
			groups[k] = g
			keys = append(keys, k)
		}
		g.count++
		if l.At.After(g.last.At) || g.last.At.IsZero() {
			g.last = l
		}
	}
	sort.SliceStable(keys, func(i, j int) bool { return groups[keys[i]].count > groups[keys[j]].count })
	var out []domain.EvidenceItem
	for i, k := range keys {
		if i == maxLogsPerTarget {
			break
		}
		g := groups[k]
		out = append(out, domain.EvidenceItem{
			Kind:     domain.EvidenceLog,
			Target:   target,
			Summary:  fmt.Sprintf("[%d회, 최근 %s] %s", g.count, g.last.At.Format("15:04:05"), textutil.Truncate(g.last.Message, maxLogSummary)),
			Priority: domain.PriorityLog,
		})
	}
	return out
}

func involvedTargets(inc domain.Incident) []string {
	out := []string{inc.RootCause}
	seen := map[string]bool{inc.RootCause: true}
	for _, t := range inc.Impacted {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// topology returns the depends_on edges touching any involved target.
func (m *Manager) topology(involved []string) []domain.TopologyEdge {
	in := map[string]bool{}
	for _, t := range involved {
		in[t] = true
	}
	var out []domain.TopologyEdge
	for _, t := range m.d.Targets {
		for _, d := range t.DependsOn {
			if in[t.Name] || in[d] {
				out = append(out, domain.TopologyEdge{From: t.Name, To: d})
			}
		}
	}
	return out
}

func topologySummary(inc domain.Incident, edges []domain.TopologyEdge) string {
	if len(inc.Impacted) == 0 && len(edges) == 0 {
		return ""
	}
	s := notify.RootImpactLine(inc)
	if len(edges) > 0 {
		parts := make([]string, 0, len(edges))
		for _, e := range edges {
			parts = append(parts, e.From+"→"+e.To)
		}
		s += "; depends_on: " + strings.Join(parts, ", ")
	}
	return s
}
