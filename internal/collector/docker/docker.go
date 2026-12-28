// Package docker collects container state, restarts, image changes and
// resource usage through a GET-only Docker socket proxy.
//
// Safety (CLAUDE.md hard rules): every request goes through getOnlyTransport,
// which refuses any non-GET method before it reaches the network; only
// /_ping, /containers/json, /containers/{id}/json and
// /containers/{id}/stats?stream=false are called. The raw docker socket is
// refused (config validation and baseURL).
//
// Attribution: metrics, change events and evidence of a container listed in
// docker.target_map belong to the mapped target. Any other container belongs
// to the docker target itself (its configured name), so its restarts and
// image changes match a configured target and reach the incident change
// context; the container name is kept in Detail["container"] and in the
// "container" metric label.
package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// maxContainers bounds how many containers are inspected per tick.
const maxContainers = 50

// Option customises New.
type Option func(*options)

type options struct {
	log *slog.Logger
	now func() time.Time
}

// WithLogger sets the logger (default: discard).
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.log = l
		}
	}
}

// withClock overrides time.Now (test hook).
func withClock(now func() time.Time) Option {
	return func(o *options) {
		if now != nil {
			o.now = now
		}
	}
}

// New builds the liveness + metrics collectors and the Snapshotter for one
// docker target. getenv is unused (the socket proxy needs no secret); it is
// kept so cmd/tersewatch builds docker targets the same way as the mysql and
// redis ones, which read their secrets through it.
func New(t config.Target, iv config.Intervals, getenv func(string) string, opts ...Option) (domain.TargetSet, error) {
	_ = getenv
	if t.Docker == nil || t.Docker.Host == "" {
		return domain.TargetSet{}, fmt.Errorf("docker target %q: docker.host is required", t.Name)
	}
	base, err := baseURL(t.Docker.Host)
	if err != nil {
		return domain.TargetSet{}, fmt.Errorf("docker target %q: %w", t.Name, err)
	}
	o := applyOptions(opts)
	hc := newHTTPClient(collector.Timeout(iv))
	eng := &httpEngine{base: base, hc: hc}
	ts := newTargetSet(t, eng, iv, o)
	ts.Close = func() error { hc.CloseIdleConnections(); return nil }
	return ts, nil
}

func applyOptions(opts []Option) options {
	o := options{log: slog.New(slog.DiscardHandler), now: time.Now}
	for _, fn := range opts {
		fn(&o)
	}
	return o
}

func newTargetSet(t config.Target, eng engine, iv config.Intervals, o options) domain.TargetSet {
	inst := &instance{
		name:      t.Name,
		eng:       eng,
		log:       o.log.With("collector", "docker", "target", t.Name),
		now:       o.now,
		watch:     map[string]bool{},
		targetMap: map[string]string{},
	}
	for _, c := range t.Docker.Containers {
		inst.watch[strings.TrimPrefix(c, "/")] = true
		inst.order = append(inst.order, strings.TrimPrefix(c, "/"))
	}
	for k, v := range t.Docker.TargetMap {
		inst.targetMap[strings.TrimPrefix(k, "/")] = v
	}
	return domain.TargetSet{
		Target: t.Name,
		Collectors: []domain.ScheduledCollector{
			collector.Entry(&livenessCollector{inst: inst}, t.Name, domain.TierLiveness, iv),
			collector.Entry(&metricsCollector{inst: inst, prev: map[string]containerState{}, cpu: map[string]cpuSample{}, absent: map[string]int{}, streaks: map[string]restartStreak{}},
				t.Name, domain.TierMetrics, iv),
		},
		Snapshotter: &snapshotter{inst: inst, timeout: collector.Timeout(iv)},
	}
}

type instance struct {
	name      string
	eng       engine
	log       *slog.Logger
	now       func() time.Time
	watch     map[string]bool // empty => all containers
	order     []string        // configured names, for "missing" reporting
	targetMap map[string]string
}

// targetFor maps a container name to its TerseWatch target: the
// docker.target_map entry, else the docker target's own name (never the
// container name, which is not a configured target).
func (in *instance) targetFor(container string) string {
	if t, ok := in.targetMap[container]; ok && t != "" {
		return t
	}
	return in.name
}

func containerName(s containerSummary) string {
	if len(s.Names) == 0 {
		return shortID(s.ID)
	}
	return strings.TrimPrefix(s.Names[0], "/")
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// watched lists the containers to inspect, sorted by name and bounded. When
// containers are configured the daemon filters by name; the exact-name check
// below is kept as defence in depth (and for proxies that ignore filters).
func (in *instance) watched(ctx context.Context) ([]containerSummary, error) {
	all, err := in.eng.ListContainers(ctx, in.order)
	if err != nil {
		return nil, err
	}
	var out []containerSummary
	for _, c := range all {
		if len(in.watch) == 0 || in.watch[containerName(c)] {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return containerName(out[i]) < containerName(out[j]) })
	if len(out) > maxContainers {
		in.log.Warn("too many containers, truncating", "count", len(out), "max", maxContainers)
		out = out[:maxContainers]
	}
	return out, nil
}

// missing returns configured container names not present in list.
func (in *instance) missing(list []containerSummary) []string {
	present := map[string]bool{}
	for _, c := range list {
		present[containerName(c)] = true
	}
	var out []string
	for _, n := range in.order {
		if !present[n] {
			out = append(out, n)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// liveness: the socket proxy / daemon answers /_ping.
// ---------------------------------------------------------------------------

type livenessCollector struct {
	inst *instance
	fail collector.FailureLog
}

func (c *livenessCollector) Name() string { return "docker:" + c.inst.name + ":liveness" }

func (c *livenessCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	res := domain.CollectResult{Target: c.inst.name, Tier: domain.TierLiveness, At: c.inst.now()}
	err := c.inst.eng.Ping(ctx)
	res.Up = collector.BoolPtr(err == nil)
	if err != nil {
		c.fail.Fail(c.inst.log, "docker liveness ping failed", err)
	} else {
		c.fail.OK(c.inst.log, "docker liveness recovered")
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// metrics: per-container state, health, restarts, CPU, memory + changes.
// ---------------------------------------------------------------------------

// containerState is what change detection compares between ticks.
type containerState struct {
	id           string
	imageID      string
	imageRef     string
	restartCount int
	startedAt    string
	seenAt       time.Time
}

type cpuSample struct {
	id     string
	total  uint64
	system uint64
}

// absentKeepTicks is how many consecutive ticks a container may be absent
// from a successful container list before its previous state is forgotten
// (20 ticks at 15s = 5 minutes), so `compose down && up` deploys still
// produce image_change / container_restart when the container reappears.
const absentKeepTicks = 20

// restartQuiet is how long a container must run without a restart before
// docker.restart_streak falls back to 0.
const restartQuiet = 10 * time.Minute

type metricsCollector struct {
	inst    *instance
	prev    map[string]containerState // by container name
	cpu     map[string]cpuSample      // by container name
	absent  map[string]int            // consecutive ticks missing from a successful list
	streaks map[string]restartStreak  // current run of restarts, by container name
}

type restartStreak struct {
	count int
	last  time.Time // when the latest restart was observed
}

// streakMetric reports how often the container restarted in place without a
// quiet period of restartQuiet in between, after adding n restarts seen now.
// It is what catches a crash loop: each outage is too short for docker.up or
// a liveness rule with a `for`. Unlike docker.restart_count (cumulative until
// the container is recreated) it falls back to 0, so a rule on it recovers;
// unlike a count over a sliding window it does not go up and down around a
// rule's threshold while the loop goes on. Restarts before TerseWatch started
// are not known and not counted.
func (c *metricsCollector) streakMetric(target, name string, n int, at time.Time) domain.Metric {
	st := c.streaks[name]
	if at.Sub(st.last) >= restartQuiet {
		st.count = 0
	}
	if n > 0 {
		st.count += n
		st.last = at
	}
	if st.count == 0 {
		delete(c.streaks, name)
	} else {
		c.streaks[name] = st
	}
	return domain.Metric{Target: target, Name: "docker.restart_streak", Value: float64(st.count), Unit: "count",
		Labels: map[string]string{"container": name}, At: at}
}

// restartsBetween counts the in-place restarts between two observations of
// one container. A recreated container (deploy, compose up) is a different
// container and counts as none. docker restart changes only StartedAt. After a
// gap of restartQuiet or more (the proxy was unreachable) it is not known how
// close together the restarts were: they count as one.
func restartsBetween(prev, cur containerState) int {
	switch {
	case prev.id != cur.id:
		return 0
	case cur.restartCount > prev.restartCount && cur.seenAt.Sub(prev.seenAt) >= restartQuiet:
		return 1
	case cur.restartCount > prev.restartCount:
		return cur.restartCount - prev.restartCount
	case validStart(cur.startedAt) && cur.startedAt != prev.startedAt:
		return 1
	default:
		return 0
	}
}

func (c *metricsCollector) Name() string { return "docker:" + c.inst.name + ":metrics" }

// Collect lists the watched containers, then inspects and samples each one.
// State pruning is driven only by the (complete) container list, never by
// how far the per-container loop got: if the ctx expires mid-loop, the
// containers not reached keep their previous state, so a restart or image
// change is still detected on the next tick.
func (c *metricsCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	in := c.inst
	at := in.now()
	res := domain.CollectResult{Target: in.name, Tier: domain.TierMetrics, At: at}
	list, err := in.watched(ctx)
	if err != nil {
		return res, fmt.Errorf("docker %s: list containers: %w", in.name, err)
	}
	for _, name := range in.missing(list) {
		labels := map[string]string{"container": name}
		res.Metrics = append(res.Metrics,
			domain.Metric{Target: in.targetFor(name), Name: "docker.present", Value: 0, Labels: labels, At: at},
			domain.Metric{Target: in.targetFor(name), Name: "docker.up", Value: 0, Labels: labels, At: at},
			c.streakMetric(in.targetFor(name), name, 0, at))
	}
	c.trackAbsence(list)

	var errs []error
	for _, f := range in.fetch(ctx, list, true) {
		name := containerName(f.summary)
		if f.skipped {
			errs = append(errs, fmt.Errorf("stopped before %s: %w", name, f.err))
			break
		}
		target := in.targetFor(name)
		if f.inspectErr != nil {
			errs = append(errs, fmt.Errorf("inspect %s: %w", name, f.inspectErr))
			continue
		}
		ins := f.inspect
		res.Metrics = append(res.Metrics, stateMetrics(target, name, ins, at)...)
		cur := stateOf(ins)
		cur.seenAt = at
		restarts := 0
		if prev, ok := c.prev[name]; ok {
			restarts = restartsBetween(prev, cur)
			res.Changes = append(res.Changes, detectChanges(target, name, prev, cur, ins, at)...)
		}
		c.prev[name] = cur
		res.Metrics = append(res.Metrics, c.streakMetric(target, name, restarts, at))

		if !ins.State.Running {
			delete(c.cpu, name)
			continue
		}
		if f.statsErr != nil {
			errs = append(errs, fmt.Errorf("stats %s: %w", name, f.statsErr))
			continue
		}
		var prevCPU *cpuSample
		if p, ok := c.cpu[name]; ok && p.id == ins.ID {
			prevCPU = &p
		}
		ms, sample := usageMetrics(target, name, ins.ID, f.stats, prevCPU, at)
		res.Metrics = append(res.Metrics, ms...)
		c.cpu[name] = sample
	}
	if len(errs) > 0 {
		err := errors.Join(errs...)
		if len(res.Metrics) == 0 {
			return res, fmt.Errorf("docker %s: %w", in.name, err)
		}
		in.log.Warn("some containers could not be collected", "err", err)
	}
	return res, nil
}

// fetchConcurrency is how many containers are inspected/sampled at once. It
// matches the HTTP client's MaxConnsPerHost (2): more would only queue.
const fetchConcurrency = 2

// fetched is the Engine API answers for one listed container.
type fetched struct {
	summary    containerSummary
	skipped    bool  // ctx was done before this container was reached
	err        error // ctx error when skipped
	inspect    containerInspect
	inspectErr error
	stats      containerStats
	statsErr   error
}

// fetch inspects (and, with withStats, samples the running ones of) every
// listed container, at most fetchConcurrency at a time. Results keep list
// order so the caller processes them deterministically; it alone touches
// collector state. Once ctx is done, containers not yet started are marked
// skipped instead of being requested.
func (in *instance) fetch(ctx context.Context, list []containerSummary, withStats bool) []fetched {
	out := make([]fetched, len(list))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(fetchConcurrency, len(list)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				f := &out[i]
				if err := ctx.Err(); err != nil {
					f.skipped, f.err = true, err
					continue
				}
				f.inspect, f.inspectErr = in.eng.Inspect(ctx, f.summary.ID)
				if withStats && f.inspectErr == nil && f.inspect.State.Running {
					f.stats, f.statsErr = in.eng.Stats(ctx, f.summary.ID)
				}
			}
		}()
	}
	for i, s := range list {
		out[i].summary = s
		next <- i
	}
	close(next)
	wg.Wait()
	return out
}

// trackAbsence ages state of containers missing from a successful list and
// forgets it after absentKeepTicks consecutive absences.
func (c *metricsCollector) trackAbsence(list []containerSummary) {
	listed := make(map[string]bool, len(list))
	for _, s := range list {
		listed[containerName(s)] = true
	}
	for name := range c.prev {
		if listed[name] {
			delete(c.absent, name)
			continue
		}
		c.absent[name]++
		delete(c.cpu, name)
		if c.absent[name] > absentKeepTicks {
			delete(c.prev, name)
			delete(c.absent, name)
			delete(c.streaks, name)
		}
	}
}

func stateOf(ins containerInspect) containerState {
	return containerState{
		id:           ins.ID,
		imageID:      ins.Image,
		imageRef:     ins.Config.Image,
		restartCount: ins.RestartCount,
		startedAt:    ins.State.StartedAt,
	}
}

func validStart(s string) bool { return s != "" && !strings.HasPrefix(s, "0001-01-01") }

// detectChanges compares two observations of one container. An image change
// implies a (re)start, so it is reported alone.
func detectChanges(target, name string, prev, cur containerState, ins containerInspect, at time.Time) []domain.ChangeEvent {
	if prev.imageID != cur.imageID || prev.imageRef != cur.imageRef {
		return []domain.ChangeEvent{{Target: target, Kind: domain.ChangeImageChange, At: at, Detail: map[string]string{
			"container":    name,
			"old_image":    prev.imageRef,
			"new_image":    cur.imageRef,
			"old_image_id": shortID(prev.imageID),
			"new_image_id": shortID(cur.imageID),
			"started_at":   cur.startedAt,
		}}}
	}
	restarted := cur.restartCount > prev.restartCount ||
		(validStart(cur.startedAt) && cur.startedAt != prev.startedAt) || cur.id != prev.id
	if !restarted {
		return nil
	}
	d := map[string]string{
		"container":          name,
		"restart_count":      strconv.Itoa(cur.restartCount),
		"prev_restart_count": strconv.Itoa(prev.restartCount),
		"started_at":         cur.startedAt,
		"prev_started_at":    prev.startedAt,
		"image":              cur.imageRef,
	}
	if ins.State.OOMKilled {
		d["oom_killed"] = "true"
	}
	if !ins.State.Running {
		d["exit_code"] = strconv.Itoa(ins.State.ExitCode)
	}
	if cur.id != prev.id {
		d["recreated"] = "true"
	}
	return []domain.ChangeEvent{{Target: target, Kind: domain.ChangeContainerRestart, At: at, Detail: d}}
}

func healthOf(ins containerInspect) string {
	if ins.State.Health == nil {
		return ""
	}
	return ins.State.Health.Status
}

// stateMetrics emits numeric state metrics. Labels carry only the stable
// container identity: the rule engine keys series by labels, so volatile
// values (state, health status, image) would split a series and an alert
// recorded under one value would never resolve under another. The textual
// state/health live in the Snapshotter evidence.
func stateMetrics(target, name string, ins containerInspect, at time.Time) []domain.Metric {
	labels := map[string]string{"container": name}
	b2f := func(b bool) float64 {
		if b {
			return 1
		}
		return 0
	}
	ms := []domain.Metric{
		{Target: target, Name: "docker.present", Value: 1, Labels: labels, At: at},
		{Target: target, Name: "docker.up", Value: b2f(ins.State.Running), Labels: labels, At: at},
		{Target: target, Name: "docker.restart_count", Value: float64(ins.RestartCount), Unit: "count", Labels: labels, At: at},
		{Target: target, Name: "docker.oom_killed", Value: b2f(ins.State.OOMKilled), Labels: labels, At: at},
	}
	if h := healthOf(ins); h != "" {
		// 1 healthy, 0 unhealthy or starting; failing streak as a separate gauge.
		ms = append(ms,
			domain.Metric{Target: target, Name: "docker.healthy", Value: b2f(h == "healthy"), Labels: labels, At: at},
			domain.Metric{Target: target, Name: "docker.health_failing_streak", Value: float64(ins.State.Health.FailingStreak), Unit: "count", Labels: labels, At: at},
		)
	}
	return ms
}

// memUsage mirrors the docker CLI: usage minus inactive file cache.
func memUsage(st containerStats) uint64 {
	u := st.MemoryStats.Usage
	for _, k := range []string{"inactive_file", "total_inactive_file"} {
		if v, ok := st.MemoryStats.Stats[k]; ok && v < u {
			return u - v
		}
	}
	if v, ok := st.MemoryStats.Stats["cache"]; ok && v < u {
		return u - v
	}
	return u
}

func usageMetrics(target, name, id string, st containerStats, prev *cpuSample, at time.Time) ([]domain.Metric, cpuSample) {
	labels := map[string]string{"container": name}
	sample := cpuSample{id: id, total: st.CPUStats.CPUUsage.TotalUsage, system: st.CPUStats.SystemUsage}
	var ms []domain.Metric
	mem := memUsage(st)
	ms = append(ms, domain.Metric{Target: target, Name: "docker.mem_usage_bytes", Value: float64(mem), Unit: "bytes", Labels: labels, At: at})
	if lim := st.MemoryStats.Limit; lim > 0 {
		ms = append(ms,
			domain.Metric{Target: target, Name: "docker.mem_limit_bytes", Value: float64(lim), Unit: "bytes", Labels: labels, At: at},
			domain.Metric{Target: target, Name: "docker.mem_percent", Value: float64(mem) / float64(lim) * 100, Unit: "%", Labels: labels, At: at})
	}
	if prev != nil && sample.total >= prev.total && sample.system > prev.system {
		cpus := float64(st.CPUStats.OnlineCPUs)
		if cpus == 0 {
			cpus = 1
		}
		pct := float64(sample.total-prev.total) / float64(sample.system-prev.system) * cpus * 100
		ms = append(ms, domain.Metric{Target: target, Name: "docker.cpu_percent", Value: pct, Unit: "%", Labels: labels, At: at})
	}
	return ms, sample
}

// ---------------------------------------------------------------------------
// snapshot: container state summary.
// ---------------------------------------------------------------------------

type snapshotter struct {
	inst    *instance
	timeout time.Duration
}

func (s *snapshotter) Snapshot(ctx context.Context) (domain.Evidence, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*s.timeout)
	defer cancel()
	in := s.inst
	ev := domain.Evidence{Target: in.name, At: in.now()}
	list, err := in.watched(ctx)
	if err != nil {
		return ev, fmt.Errorf("docker %s snapshot: %w", in.name, err)
	}
	for _, name := range in.missing(list) {
		ev.Items = append(ev.Items, domain.EvidenceItem{Kind: domain.EvidenceContainer, Target: in.targetFor(name),
			Summary: fmt.Sprintf("container %s: missing (not found via docker API)", name), Priority: domain.PriorityLockOrQ})
	}
	for _, f := range in.fetch(ctx, list, false) {
		name := containerName(f.summary)
		err := f.inspectErr
		if f.skipped {
			err = f.err
		}
		if err != nil {
			in.log.Warn("snapshot: inspect failed", "container", name, "err", err)
			continue
		}
		ev.Items = append(ev.Items, containerItem(in.targetFor(name), name, f.inspect))
	}
	// Unhealthy / not running first.
	sort.SliceStable(ev.Items, func(i, j int) bool { return ev.Items[i].Priority < ev.Items[j].Priority })
	return ev, nil
}

func containerItem(target, name string, ins containerInspect) domain.EvidenceItem {
	var b strings.Builder
	fmt.Fprintf(&b, "container %s: state=%s", name, ins.State.Status)
	if h := healthOf(ins); h != "" {
		fmt.Fprintf(&b, " health=%s", h)
		if ins.State.Health.FailingStreak > 0 {
			fmt.Fprintf(&b, " failing_streak=%d", ins.State.Health.FailingStreak)
		}
	}
	fmt.Fprintf(&b, " restarts=%d started_at=%s image=%s (%s)", ins.RestartCount, ins.State.StartedAt, ins.Config.Image, shortID(ins.Image))
	if !ins.State.Running {
		fmt.Fprintf(&b, " exit_code=%d finished_at=%s", ins.State.ExitCode, ins.State.FinishedAt)
	}
	if ins.State.OOMKilled {
		b.WriteString(" oom_killed=true")
	}
	prio := domain.PriorityOther
	if !ins.State.Running || healthOf(ins) == "unhealthy" || ins.State.OOMKilled {
		prio = domain.PriorityLockOrQ
	}
	return domain.EvidenceItem{Kind: domain.EvidenceContainer, Target: target, Summary: b.String(), Priority: prio}
}
