package httpcollector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

// actuatorMetric describes one /actuator/metrics/{name} read.
type actuatorMetric struct {
	name  string // actuator meter name
	query string // optional raw query (e.g. tag filter)
}

// The meters read every metrics tick. Kept short on purpose: each is one
// cheap local GET.
var (
	mUptime     = actuatorMetric{name: "process.uptime"}
	mJVMMem     = actuatorMetric{name: "jvm.memory.used"}
	mThreads    = actuatorMetric{name: "jvm.threads.live"}
	mHikActive  = actuatorMetric{name: "hikaricp.connections.active"}
	mHikPending = actuatorMetric{name: "hikaricp.connections.pending"}
	mHikMax     = actuatorMetric{name: "hikaricp.connections.max"}
	mReqs       = actuatorMetric{name: "http.server.requests"}
	mReqsP95    = actuatorMetric{name: "http.server.requests.percentile", query: "tag=phi:0.95"}
	mSysCPU     = actuatorMetric{name: "system.cpu.usage"}
)

type measurement struct {
	Statistic string  `json:"statistic"`
	Value     float64 `json:"value"`
}

type meterResponse struct {
	Name         string        `json:"name"`
	BaseUnit     string        `json:"baseUnit"`
	Measurements []measurement `json:"measurements"`
}

func (m meterResponse) stat(name string) (float64, bool) {
	for _, s := range m.Measurements {
		if strings.EqualFold(s.Statistic, name) {
			return s.Value, true
		}
	}
	return 0, false
}

// errUnavailable marks a meter the application does not expose (404).
var errUnavailable = errors.New("meter not available")

// Actuator is the metrics-tier collector (and Snapshotter) of an http target
// exposing Spring Boot Actuator.
type Actuator struct {
	target string
	base   string // without trailing slash, e.g. http://localhost:8080/actuator
	client *http.Client
	now    func() time.Time

	// state from the previous tick (sequential calls only)
	prevUptime   *float64
	prevReqCount *float64
	prevReqTotal *float64
	unavailable  map[string]time.Time // meter -> retry after

	// reportTLS: emit domain.MetricTLSCertDaysLeft from the /health
	// response hops (see actuatorReportsTLS).
	reportTLS bool
	certs     certEmitter
}

func newActuator(target, base string, client *http.Client) *Actuator {
	return &Actuator{
		target:      target,
		base:        strings.TrimRight(base, "/"),
		client:      client,
		now:         time.Now,
		unavailable: map[string]time.Time{},
	}
}

// Name implements domain.Collector.
func (a *Actuator) Name() string { return "http:" + a.target + ":metrics" }

// Collect reads /health and a fixed set of meters. Meters the application
// does not expose (404) are skipped and re-probed every 10 minutes.
func (a *Actuator) Collect(ctx context.Context) (domain.CollectResult, error) {
	now := a.now()
	out := &emitter{target: a.target, now: now, res: domain.CollectResult{Target: a.target, Tier: domain.TierMetrics, At: now}}
	var errs []error

	h, f, err := a.health(ctx)
	if a.reportTLS {
		out.res.Metrics = append(out.res.Metrics, a.certs.metrics(a.target, f, now)...)
	}
	if err != nil {
		errs = append(errs, err)
	} else {
		v := 0.0
		if strings.EqualFold(h.Status, "UP") {
			v = 1
		}
		out.add("actuator.health", v, "")
	}

	for _, r := range meterReads {
		m, err := a.meter(ctx, r.m, now)
		if err != nil {
			if !errors.Is(err, errUnavailable) {
				errs = append(errs, err)
			}
			continue
		}
		if r.emit != nil {
			r.emit(a, m, out)
		} else if v, ok := m.stat("VALUE"); ok {
			out.add(r.m.name, v, r.unit)
		}
	}

	if len(errs) > 0 {
		return out.res, fmt.Errorf("actuator %s: %w", a.target, errors.Join(errs...))
	}
	return out.res, nil
}

// emitter collects one tick's metrics and changes.
type emitter struct {
	target string
	now    time.Time
	res    domain.CollectResult
}

func (e *emitter) add(name string, v float64, unit string) {
	e.res.Metrics = append(e.res.Metrics, domain.Metric{Target: e.target, Name: name, Value: v, Unit: unit, At: e.now})
}

// meterReads is the fixed list of meters read every tick, in request order.
// A meter without emit is a gauge: its VALUE under the meter name and unit.
var meterReads = []struct {
	m    actuatorMetric
	unit string
	emit func(a *Actuator, m meterResponse, out *emitter)
}{
	{m: mUptime, emit: (*Actuator).emitUptime},
	{m: mJVMMem, unit: "bytes"},
	{m: mThreads, unit: "count"},
	{m: mHikActive, unit: "count"},
	{m: mHikPending, unit: "count"},
	{m: mHikMax, unit: "count"},
	{m: mSysCPU, unit: "ratio"},
	{m: mReqs, emit: (*Actuator).emitRequests},
	// p95 only exists when percentiles are enabled in the application. It
	// is NOT a true overall p95: the metrics endpoint merges the meters of
	// every uri/method/status tag combination with a sum (only MAX uses
	// max), so with N active series the value is the sum of N per-series
	// p95s. Treat it as a coarse trend signal (README "Spring Actuator").
	{m: mReqsP95, emit: emitP95},
}

// emitUptime emits process.uptime and detects a restart (uptime went down).
func (a *Actuator) emitUptime(m meterResponse, out *emitter) {
	v, ok := m.stat("VALUE")
	if !ok {
		return
	}
	out.add("process.uptime", v, "s")
	if a.prevUptime != nil && v < *a.prevUptime {
		out.res.Changes = append(out.res.Changes, domain.ChangeEvent{
			Target: a.target,
			Kind:   domain.ChangeProcessRestart,
			At:     out.now,
			Detail: map[string]string{
				"what":            "jvm_process",
				"old_uptime_secs": fmt.Sprintf("%.0f", *a.prevUptime),
				"new_uptime_secs": fmt.Sprintf("%.0f", v),
			},
		})
	}
	a.prevUptime = &v
}

// emitRequests emits the request count, max and the average latency since
// the previous tick.
func (a *Actuator) emitRequests(m meterResponse, out *emitter) {
	count, okC := m.stat("COUNT")
	total, okT := m.stat("TOTAL_TIME")
	if okC {
		out.add("http.server.requests.count", count, "count")
	}
	if mx, ok := m.stat("MAX"); ok {
		out.add("http.server.requests.max_ms", toMillis(mx, m.BaseUnit), "ms")
	}
	if !okC || !okT {
		return
	}
	if a.prevReqCount != nil && a.prevReqTotal != nil {
		dc, dt := count-*a.prevReqCount, total-*a.prevReqTotal
		if dc > 0 && dt >= 0 {
			out.add("http.server.requests.avg_ms", toMillis(dt/dc, m.BaseUnit), "ms")
		}
	}
	a.prevReqCount, a.prevReqTotal = &count, &total
}

func emitP95(_ *Actuator, m meterResponse, out *emitter) {
	if v, ok := m.stat("VALUE"); ok {
		out.add("http.server.requests.p95_ms", toMillis(v, m.BaseUnit), "ms")
	}
}

func toMillis(v float64, baseUnit string) float64 {
	switch strings.ToLower(baseUnit) {
	case "milliseconds", "ms":
		return v
	case "nanoseconds", "ns":
		return v / 1e6
	case "microseconds", "us":
		return v / 1e3
	default: // Spring Boot default: seconds
		return v * 1000
	}
}

func (a *Actuator) meter(ctx context.Context, m actuatorMetric, now time.Time) (meterResponse, error) {
	key := m.name + "?" + m.query
	if until, ok := a.unavailable[key]; ok && now.Before(until) {
		return meterResponse{}, errUnavailable
	}
	u := a.base + "/metrics/" + url.PathEscape(m.name)
	if m.query != "" {
		u += "?" + m.query
	}
	status, body, err := get(ctx, a.client, u, maxJSONBody)
	if err != nil {
		return meterResponse{}, fmt.Errorf("meter %s: %w", m.name, err)
	}
	if status == http.StatusNotFound {
		a.unavailable[key] = now.Add(unavailableWait)
		return meterResponse{}, errUnavailable
	}
	delete(a.unavailable, key)
	if status != http.StatusOK {
		return meterResponse{}, fmt.Errorf("meter %s: status %d", m.name, status)
	}
	var r meterResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return meterResponse{}, fmt.Errorf("meter %s: decode: %w", m.name, err)
	}
	return r, nil
}

type healthResponse struct {
	Status     string                    `json:"status"`
	Components map[string]healthResponse `json:"components"`
}

// health reads /health. Actuator answers 503 with a JSON body when DOWN, so
// the body is parsed for any status. The fetched response (TLS state
// included) is returned even when the body is unusable.
func (a *Actuator) health(ctx context.Context) (healthResponse, fetched, error) {
	f, err := fetch(ctx, a.client, a.base+"/health", maxJSONBody)
	if err != nil {
		return healthResponse{}, f, fmt.Errorf("health: %w", err)
	}
	var h healthResponse
	if err := json.Unmarshal(f.body, &h); err != nil || h.Status == "" {
		return healthResponse{}, f, fmt.Errorf("health: status %d, unparseable body", f.status)
	}
	return h, f, nil
}

// Snapshot implements domain.Snapshotter: the health status of the
// application and of its top-level components. Component details (which
// may hold hostnames, versions or credentials) are never included.
func (a *Actuator) Snapshot(ctx context.Context) (domain.Evidence, error) {
	ev := domain.Evidence{Target: a.target, At: a.now()}
	h, _, err := a.health(ctx)
	if err != nil {
		return ev, fmt.Errorf("actuator snapshot %s: %w", a.target, err)
	}
	ev.Items = append(ev.Items, domain.EvidenceItem{
		Kind:     domain.EvidenceMetric,
		Target:   a.target,
		Summary:  summariseHealth(h),
		Priority: domain.PriorityLockOrQ,
	})
	return ev, nil
}

func summariseHealth(h healthResponse) string {
	comps := make(map[string]string, len(h.Components))
	for n, c := range h.Components {
		comps[n] = c.Status
	}
	return HealthSummary(h.Status, comps)
}

// HealthSummary renders the actuator health evidence: the overall status and
// the top-level components' statuses (component name → status), non-UP
// first then by name, at most maxHealthComps (20) listed; names are cut to
// 64 bytes and statuses to 16. Exported so other packages (the AI eval
// fixtures) render byte-identical summaries.
func HealthSummary(status string, components map[string]string) string {
	names := make([]string, 0, len(components))
	for n := range components {
		names = append(names, n)
	}
	sort.Strings(names)
	// Non-UP components first: they are what matters.
	sort.SliceStable(names, func(i, j int) bool {
		ui := strings.EqualFold(components[names[i]], "UP")
		uj := strings.EqualFold(components[names[j]], "UP")
		return !ui && uj
	})
	var b strings.Builder
	fmt.Fprintf(&b, "actuator health %s", textutil.TruncateBytes(status, 16))
	if len(names) > 0 {
		b.WriteString(" (")
		for i, n := range names {
			if i == maxHealthComps {
				fmt.Fprintf(&b, ", +%d more", len(names)-i)
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%s=%s", textutil.TruncateBytes(n, 64), textutil.TruncateBytes(components[n], 16))
		}
		b.WriteString(")")
	}
	return b.String()
}
