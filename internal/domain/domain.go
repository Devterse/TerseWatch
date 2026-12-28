// Package domain holds the shared types and interfaces that every TerseWatch
// package depends on. It has no dependencies other than the standard library.
//
// Changing an exported signature here is an architecture change: agree it
// with the architect first.
package domain

import (
	"context"
	"sort"
	"time"
)

// ---------------------------------------------------------------------------
// Collection
// ---------------------------------------------------------------------------

// Tier is the collection cadence class of a collector.
type Tier string

const (
	TierLiveness Tier = "liveness" // default 10s
	TierMetrics  Tier = "metrics"  // default 15s
	TierHeavy    Tier = "heavy"    // default 5m
	TierStream   Tier = "stream"   // log tail / marker tail: polled frequently, emits only new lines
)

// Metric is one sampled value.
type Metric struct {
	Target string            `json:"target"`
	Name   string            `json:"name"` // e.g. "cpu.percent", "mysql.threads_connected"
	Value  float64           `json:"value"`
	Unit   string            `json:"unit,omitempty"` // e.g. "%", "bytes", "ms", "count"
	Labels map[string]string `json:"labels,omitempty"`
	At     time.Time         `json:"at"`
}

// Well-known metric names shared by collectors, rules, storage and incidents.
const (
	MetricUp        = "up"         // liveness: 1 up, 0 down (from CollectResult.Up)
	MetricLogErrors = "log.errors" // matching error lines in the last 60s
	// MetricTLSCertDaysLeft is the days until the earliest-expiring certificate
	// in the served chain expires (negative once expired); https http targets only.
	MetricTLSCertDaysLeft = "http.tls_cert_days_left"
)

// ChangeKind classifies a ChangeEvent.
type ChangeKind string

const (
	ChangeContainerRestart ChangeKind = "container_restart"
	ChangeImageChange      ChangeKind = "image_change"
	ChangeProcessRestart   ChangeKind = "process_restart"
	ChangeConfigChange     ChangeKind = "config_change"
	ChangeDeploy           ChangeKind = "deploy"
)

// ChangeEvent records that something about a target changed. File contents are
// never read or stored; Detail holds only metadata (old/new tag, version,
// commit, path, mtime, ...).
type ChangeEvent struct {
	Target string            `json:"target"`
	Kind   ChangeKind        `json:"kind"`
	At     time.Time         `json:"at"`
	Detail map[string]string `json:"detail,omitempty"`
}

// LogEvent is a new error-level log line detected by the log collector.
type LogEvent struct {
	Target   string    `json:"target"`
	At       time.Time `json:"at"`
	Level    string    `json:"level"`
	Template string    `json:"template"` // message with numbers/ids/quoted values normalised, used for dedupe
	Message  string    `json:"message"`  // raw line, truncated; MUST pass masking before reaching AI
}

// CollectResult is everything one Collect call produced.
type CollectResult struct {
	Target  string        `json:"target"`
	Tier    Tier          `json:"tier"`
	At      time.Time     `json:"at"`
	Up      *bool         `json:"up,omitempty"` // set by liveness-capable collectors
	Metrics []Metric      `json:"metrics,omitempty"`
	Changes []ChangeEvent `json:"changes,omitempty"`
	Logs    []LogEvent    `json:"logs,omitempty"`
}

// Empty reports whether the result carries nothing to store: no up flag
// (stored as a metric), metrics, changes or logs.
func (r CollectResult) Empty() bool {
	return r.Up == nil && len(r.Metrics) == 0 && len(r.Changes) == 0 && len(r.Logs) == 0
}

// Collector collects one target at one tier. A collector instance is called
// sequentially by the scheduler (never concurrently with itself), always with
// a ctx carrying a per-target timeout.
type Collector interface {
	Name() string // stable unique id, e.g. "mysql:main-db:metrics"
	Collect(ctx context.Context) (CollectResult, error)
}

// EvidenceKind classifies an EvidenceItem.
type EvidenceKind string

const (
	EvidenceRule            EvidenceKind = "rule" // what fired
	EvidenceTopology        EvidenceKind = "topology"
	EvidenceMetric          EvidenceKind = "metric"
	EvidenceBaseline        EvidenceKind = "baseline"
	EvidenceChange          EvidenceKind = "change"
	EvidenceLock            EvidenceKind = "lock"
	EvidenceQuery           EvidenceKind = "query"
	EvidenceLog             EvidenceKind = "log"
	EvidenceRedisInfo       EvidenceKind = "redis_info"
	EvidenceContainer       EvidenceKind = "container"
	EvidenceSimilarIncident EvidenceKind = "similar_incident"
)

// Evidence priorities used for token-budget truncation (lower = kept first).
const (
	PriorityRule     = 0
	PriorityChange   = 10
	PriorityBaseline = 20
	PrioritySimilar  = 30
	PriorityLockOrQ  = 40
	PriorityLog      = 50
	PriorityOther    = 60
)

// EvidenceItem is one citable piece of evidence. ID ("E1", "E2", ...) is
// assigned by the incident package when the context is assembled; collectors'
// Snapshotters leave it empty.
type EvidenceItem struct {
	ID       string       `json:"id"`
	Kind     EvidenceKind `json:"kind"`
	Target   string       `json:"target,omitempty"`
	Summary  string       `json:"summary"` // already-shortened text
	Priority int          `json:"priority"`
}

// Evidence is the output of a Snapshotter.
type Evidence struct {
	Target string         `json:"target"`
	At     time.Time      `json:"at"`
	Items  []EvidenceItem `json:"items"`
}

// Snapshotter captures volatile diagnostic evidence at incident time
// (locks, running queries, Redis INFO, recent error logs, ...). Optional:
// collectors that support it also implement this interface.
type Snapshotter interface {
	Snapshot(ctx context.Context) (Evidence, error)
}

// ---------------------------------------------------------------------------
// Rules & incidents
// ---------------------------------------------------------------------------

// Severity of a rule / incident.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
)

// AlertState is the transition emitted by the rule engine.
type AlertState string

const (
	AlertFiring   AlertState = "firing"
	AlertResolved AlertState = "resolved"
)

// AlertEvent is emitted by the rule engine when a rule starts firing (after
// its `for` duration) or recovers. Dedupe is the rule engine's job: one
// firing per (Rule, Target, Labels) until resolved.
type AlertEvent struct {
	State     AlertState        `json:"state"`
	Rule      string            `json:"rule"`
	Target    string            `json:"target"`
	Signal    string            `json:"signal"` // signal kind, e.g. "threshold", "down", "log_error", "trend"
	Metric    string            `json:"metric,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"` // series identity labels (e.g. path=/data); part of the alert key
	Value     float64           `json:"value"`
	Threshold float64           `json:"threshold"`
	Op        string            `json:"op,omitempty"` // ">", "<", ...
	Severity  Severity          `json:"severity"`
	Since     time.Time         `json:"since"` // when the condition first became true (firing) / incident start (resolved)
	At        time.Time         `json:"at"`
	Message   string            `json:"message"` // human readable one-liner
	// NoData marks a resolution caused by the series no longer being reported
	// (e.g. a cert host that disappeared) rather than the condition clearing.
	NoData bool `json:"no_data,omitempty"`
}

// IncidentSignature is the deterministic key used to find similar incidents.
type IncidentSignature struct {
	RootCause string `json:"root_cause"`
	Rule      string `json:"rule"`
	Signal    string `json:"signal,omitempty"`
}

// IncidentStatus of an incident.
type IncidentStatus string

const (
	IncidentOpen     IncidentStatus = "open"
	IncidentResolved IncidentStatus = "resolved"
	IncidentMerged   IncidentStatus = "merged" // folded into another incident; excluded from similar-incident matching
)

// MessageRef identifies a message sent by a Notifier so it can be edited later.
type MessageRef struct {
	Channel   string `json:"channel"` // notifier Name()
	ChatID    int64  `json:"chat_id"`
	MessageID int64  `json:"message_id"`
}

// Incident is a grouped failure: one root cause plus impacted targets.
type Incident struct {
	ID         int64             `json:"id"`
	Signature  IncidentSignature `json:"signature"`
	RootCause  string            `json:"root_cause"`
	Impacted   []string          `json:"impacted,omitempty"`
	Severity   Severity          `json:"severity"`
	Status     IncidentStatus    `json:"status"`
	Summary    string            `json:"summary"`
	StartedAt  time.Time         `json:"started_at"`
	ResolvedAt *time.Time        `json:"resolved_at,omitempty"`
	Alerts     []AlertEvent      `json:"alerts,omitempty"`
	Messages   []MessageRef      `json:"messages,omitempty"`
}

// Baseline compares a metric's current value with its usual values.
type Baseline struct {
	Target     string            `json:"target"`
	Metric     string            `json:"metric"`
	Labels     map[string]string `json:"labels,omitempty"`
	Current    float64           `json:"current"`
	LastWeek   *float64          `json:"last_week,omitempty"`   // same time last week ±15m avg (5m rollup); nil if insufficient data
	Rolling24h *float64          `json:"rolling_24h,omitempty"` // 24h rolling avg (1h rollup); nil if insufficient data
	Unit       string            `json:"unit,omitempty"`
}

// Resolution is a /resolve note. Several per incident; the latest is the
// representative one.
type Resolution struct {
	IncidentID int64     `json:"incident_id"`
	Note       string    `json:"note"`
	At         time.Time `json:"at"`
	ChatID     int64     `json:"chat_id"`
}

// MatchLevel says how a similar incident matched.
type MatchLevel string

const (
	MatchSignature  MatchLevel = "signature"   // same root cause + rule (+signal)
	MatchTargetOnly MatchLevel = "target_only" // same root cause target only
)

// SimilarIncident is a past incident related to the current one.
type SimilarIncident struct {
	IncidentID int64         `json:"incident_id"`
	StartedAt  time.Time     `json:"started_at"`
	Duration   time.Duration `json:"duration"`
	Resolution string        `json:"resolution,omitempty"` // representative (latest) note
	Match      MatchLevel    `json:"match"`
}

// TopologyEdge is a depends_on edge: From depends on To.
type TopologyEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// IncidentContext is the frozen analysis context saved at detection time and
// fed both to rule-based messages and to the AI Analyzer.
type IncidentContext struct {
	Incident  Incident          `json:"incident"`
	Topology  []TopologyEdge    `json:"topology,omitempty"`
	Changes   []ChangeEvent     `json:"changes,omitempty"`
	Baselines []Baseline        `json:"baselines,omitempty"`
	Similar   []SimilarIncident `json:"similar,omitempty"`
	Evidence  []EvidenceItem    `json:"evidence"` // includes change/baseline/similar items, with IDs E1..En
	CreatedAt time.Time         `json:"created_at"`
}

// ---------------------------------------------------------------------------
// AI analysis
// ---------------------------------------------------------------------------

// Confidence of an analysis.
type Confidence string

const (
	ConfidenceHigh   Confidence = "high"   // 높음
	ConfidenceMedium Confidence = "medium" // 중간
	ConfidenceLow    Confidence = "low"    // 낮음
)

// Korean returns the Korean label (높음/중간/낮음) used in messages.
func (c Confidence) Korean() string {
	switch c {
	case ConfidenceHigh:
		return "높음"
	case ConfidenceMedium:
		return "중간"
	default:
		return "낮음"
	}
}

// Citation links an evidence ID to the claim it supports.
type Citation struct {
	EvidenceID string `json:"evidence_id"`
	Claim      string `json:"claim"`
}

// Analysis is the AI root-cause analysis result.
type Analysis struct {
	Cause            string     `json:"cause"`
	Confidence       Confidence `json:"confidence"`
	Citations        []Citation `json:"citations,omitempty"`
	Speculations     []string   `json:"speculations,omitempty"`
	ImmediateActions []string   `json:"immediate_actions,omitempty"`
	PermanentFixes   []string   `json:"permanent_fixes,omitempty"`
	Insufficient     bool       `json:"insufficient,omitempty"`
	NextChecks       []string   `json:"next_checks,omitempty"`
	Structured       bool       `json:"structured"`         // false => parse failed, only RawText
	RawText          string     `json:"raw_text,omitempty"` // fallback text (length-limited)
	Disabled         bool       `json:"disabled,omitempty"` // AI disabled (no API key)
}

// Analyzer performs AI root-cause analysis. Implementations MUST apply token
// budget truncation, masking and rate limiting before any network call. When
// no API key is configured, a disabled implementation returns
// Analysis{Disabled: true} without error.
type Analyzer interface {
	Analyze(ctx context.Context, inc IncidentContext) (Analysis, error)
}

// ---------------------------------------------------------------------------
// Notification
// ---------------------------------------------------------------------------

// MessageKind classifies an outgoing message.
type MessageKind string

const (
	MsgIncident   MessageKind = "incident"   // first rule-based alert
	MsgAnalysis   MessageKind = "analysis"   // AI analysis appended (edit or follow-up)
	MsgRecovery   MessageKind = "recovery"   // recovery notice
	MsgReport     MessageKind = "report"     // morning health report
	MsgReply      MessageKind = "reply"      // bot command reply
	MsgWarning    MessageKind = "warning"    // early warning
	MsgReminder   MessageKind = "reminder"   // "still ongoing" reminder for a long incident
	MsgEscalation MessageKind = "escalation" // an open warning incident became critical
	MsgSelf       MessageKind = "self"       // TerseWatch's own health problem (best effort)
)

// AlertMessage is a rendered outgoing message.
type AlertMessage struct {
	Kind       MessageKind `json:"kind"`
	IncidentID int64       `json:"incident_id,omitempty"`
	Text       string      `json:"text"`              // rendered text (channel specific formatting is the notifier's job)
	ChatID     int64       `json:"chat_id,omitempty"` // 0 => notifier default chat(s)
	ReplyTo    int64       `json:"reply_to,omitempty"`
}

// Notifier is a notification channel.
type Notifier interface {
	Name() string
	Send(ctx context.Context, msg AlertMessage) error
}

// EditableNotifier is optionally implemented by channels that can return a
// reference to a sent message and edit it later (Telegram editMessageText).
// Channels without it receive the AI analysis as a follow-up Send.
type EditableNotifier interface {
	Notifier
	SendTracked(ctx context.Context, msg AlertMessage) ([]MessageRef, error)
	Edit(ctx context.Context, ref MessageRef, msg AlertMessage) error
}

// ---------------------------------------------------------------------------
// Storage
// ---------------------------------------------------------------------------

// Retention policy.
type Retention struct {
	Raw           time.Duration // default 48h
	Rollup5m      time.Duration // default 15d
	Rollup1h      time.Duration // default 90d
	Changes       time.Duration // default 30d (also prunes LastNotified marks)
	EvidenceBlobs time.Duration // default 90d (incident rows + resolutions are never deleted)
}

// DefaultRetention returns the documented defaults.
func DefaultRetention() Retention {
	return Retention{
		Raw:           48 * time.Hour,
		Rollup5m:      15 * 24 * time.Hour,
		Rollup1h:      90 * 24 * time.Hour,
		Changes:       30 * 24 * time.Hour,
		EvidenceBlobs: 90 * 24 * time.Hour,
	}
}

// MetricPoint is a stored (possibly rolled-up) value.
type MetricPoint struct {
	At    time.Time `json:"at"`
	Value float64   `json:"value"` // avg for rollups
	Min   float64   `json:"min"`
	Max   float64   `json:"max"`
	Count int       `json:"count"`
}

// Resolution of a metric query.
type Granularity string

const (
	GranRaw Granularity = "raw"
	Gran5m  Granularity = "5m"
	Gran1h  Granularity = "1h"
)

// Store persists metrics, changes, incidents, snapshots and resolutions.
// Implementations must be safe for concurrent use.
type Store interface {
	SaveResult(ctx context.Context, r CollectResult) error // metrics + changes + logs
	LatestMetrics(ctx context.Context, target string) ([]Metric, error)
	MetricSeries(ctx context.Context, target, metric string, g Granularity, from, to time.Time) ([]MetricPoint, error)
	RecentLogs(ctx context.Context, target string, since time.Time, limit int) ([]LogEvent, error)
	// SeriesLabels returns the distinct label sets stored for target+metric
	// (nil/empty map for an unlabelled series), in a stable order.
	SeriesLabels(ctx context.Context, target, metric string) ([]map[string]string, error)
	// MetricSeriesFor is MetricSeries restricted to the single series whose
	// labels equal labels exactly (nil and empty are the same: no labels).
	MetricSeriesFor(ctx context.Context, target, metric string, labels map[string]string, g Granularity, from, to time.Time) ([]MetricPoint, error)

	ChangesBetween(ctx context.Context, targets []string, from, to time.Time) ([]ChangeEvent, error)
	// Baseline compares the series identified by target+metric+labels (exact
	// match; nil == no labels) with its usual values.
	Baseline(ctx context.Context, target, metric string, labels map[string]string, at time.Time) (Baseline, error)

	CreateIncident(ctx context.Context, inc Incident) (int64, error)
	UpdateIncident(ctx context.Context, inc Incident) error
	GetIncident(ctx context.Context, id int64) (Incident, error) // ErrNotFound if missing
	OpenIncidents(ctx context.Context) ([]Incident, error)
	SaveContext(ctx context.Context, ic IncidentContext) error
	LoadContext(ctx context.Context, incidentID int64) (IncidentContext, error) // ErrNotFound if missing / expired

	SaveResolution(ctx context.Context, r Resolution) error
	Resolutions(ctx context.Context, incidentID int64) ([]Resolution, error) // newest first
	SimilarIncidents(ctx context.Context, sig IncidentSignature, excludeID int64, limit int) ([]SimilarIncident, error)

	// LastNotified returns when a notification with this key (e.g. an early
	// warning's AlertKey) was last sent; the zero time if never. Used for
	// cooldowns that must survive restarts.
	LastNotified(ctx context.Context, key string) (time.Time, error)
	SetLastNotified(ctx context.Context, key string, at time.Time) error

	Rollup(ctx context.Context, now time.Time) error
	ApplyRetention(ctx context.Context, now time.Time, r Retention) error
	Close() error
}

// ErrNotFound is returned by Store lookups that find nothing.
var ErrNotFound = notFoundError{}

type notFoundError struct{}

func (notFoundError) Error() string { return "not found" }

// ScheduledCollector is a Collector with its cadence and per-call timeout.
type ScheduledCollector struct {
	Collector Collector
	Target    string // target the collector's results belong to (used for failure results)
	Tier      Tier
	Interval  time.Duration
	Timeout   time.Duration
}

// TargetSet is what a collector package builds for one configured target:
// its per-tier collectors, an optional Snapshotter and a Close func releasing
// connections (may be nil).
type TargetSet struct {
	Target      string
	Collectors  []ScheduledCollector
	Snapshotter Snapshotter // nil if the target has no volatile evidence
	Close       func() error
}

// AlertKey returns the identity of an alert series: rule + target + sorted
// labels. The rule engine and the incident manager must both key on it.
func AlertKey(rule, target string, labels map[string]string) string {
	k := rule + "\x00" + target
	if len(labels) == 0 {
		return k
	}
	names := make([]string, 0, len(labels))
	for n := range labels {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		k += "\x00" + n + "=" + labels[n]
	}
	return k
}

// Key returns AlertKey for the event.
func (e AlertEvent) Key() string { return AlertKey(e.Rule, e.Target, e.Labels) }
