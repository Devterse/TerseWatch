// Package incident groups alert events into incidents using the depends_on
// graph, captures volatile evidence, assembles the frozen analysis context,
// sends the rule-based first alert and appends the asynchronous AI analysis.
//
// Alert identity is domain.AlertEvent.Key() (rule + target + labels), the
// same key the rule engine uses, so labelled series (disk path=/ and
// path=/data) are tracked independently.
//
// Grouping behaviour (documented contract):
//
//   - Dedupe: a firing key already active in an open incident only updates
//     the stored alert (value/at); no new message.
//   - Attach: when target T fires and T (transitively) depends_on a target
//     that is the root cause or an impacted member of an open incident — or T
//     is itself a member — the alert is attached to that incident (T becomes
//     an impacted target) and the first alert message is edited. If several
//     incidents match, the oldest wins. A critical alert joining an incident
//     announced as a warning also sends a new message (Escalation below).
//     When T is a new member, the analysis
//     context is rebuilt like on a re-root (new generation; T's recent
//     changes, firing-metric baseline, rule and snapshot evidence; snapshots
//     already taken for other members are reused), saved again, the message
//     is edited and the AI analysis is rescheduled. Attaches within
//     AttachCoalesce are coalesced into one rebuild.
//   - Post-detection window: MetricWindow after detection (or earlier, at
//     recovery) a summary of the fired metrics after detection is appended
//     to the stored context as a new evidence item (no message of its own).
//     If the AI analysis runs after the window has elapsed it is captured
//     first so the analysis sees it.
//   - Re-root: when T fires and the root cause R of one or more open
//     incidents (transitively) depends_on T, the oldest such incident is
//     re-rooted: RootCause=T, old root/impacted become impact, signature
//     becomes (T, rule, signal), the analysis context is rebuilt and saved
//     again (SaveContext must upsert), the message is edited, a short
//     follow-up note is sent to non-editable channels and a new AI analysis is
//     scheduled (pending analyses of the old root are discarded). Other
//     matching incidents are merged into it: they get Status=merged, summary
//     "#N에 병합", their messages are edited to say so and no recovery
//     message is sent for them.
//   - Otherwise a new incident is opened with T as root cause.
//   - Resolve: when every active alert of an incident has resolved, the
//     incident is marked resolved and a recovery message is sent.
//
// Concurrency: Manager.mu only guards in-memory state transitions (grouping
// decisions are atomic under it). All I/O — store writes, context building,
// sends and edits — happens outside that lock. Writes of the incident row,
// message edits and the recovery message run on the incident's own ioWorker
// goroutine (one per incident at a time, triggers coalesced), so they are
// serialised without a lock and a slow Telegram never delays another
// incident's first alert. A new
// incident is created in memory first (so concurrent dependents attach to
// it), then persisted; its first alert is sent as soon as the context is
// built or FirstAlertBudget (default 1s) elapses, whichever is first — in the
// latter case a provisional message is sent and edited once the context is
// ready.
//
// Restart: Restore reloads open incidents with their firing alerts marked
// "unconfirmed". A firing event for such a key confirms it (no new message).
// Keys not confirmed within RestoreGrace (derived from the longest rule
// `for` and the slowest collection interval, at least 10m; see
// RestoreGraceFor) are dropped; an
// incident left without active alerts is resolved with a recovery message
// noting it recovered while TerseWatch was down / was not re-confirmed.
//
// Reminders: with Config.RemindEvery > 0 an open incident gets a MsgReminder
// at StartedAt + k·RemindEvery (k = 1, 2, …), replying to its first alert
// (see remind.go). One timer goroutine per open incident, stopped by
// recovery, merge and Shutdown; the send itself runs on the ioWorker so it
// never follows the recovery message. A muted reminder is skipped, not
// queued. After Restore the schedule continues from StartedAt; reminders
// missed while TerseWatch was down are not replayed.
//
// Escalation: an edit makes no notification, so when a critical alert fires
// in an incident whose chats were only told about warnings (attach or
// re-root), a MsgEscalation replying to the first alert is sent once. It is
// armed again when no critical alert is firing any more. Further criticals of
// an incident already announced as critical stay edits (that is the
// grouping). A muted escalation is sent after the mute ends and a failed one
// is retried with the backoff of the first alert, both only while a critical
// alert is still firing. After a restart the restored alerts count as
// announced (see escalate.go).
//
// Muting: every mute decision uses the incident's CURRENT root cause, read
// under Manager.mu when the send happens (a re-root during FirstAlertBudget
// is honoured). While the root is muted (global or per-target), incidents are
// still created, snapshotted and stored, but the first alert is HELD: no
// message, no automatic AI analysis (/incident and /status still work). A
// held first alert is sent in full (tracked, evidence, AI) at the first check
// after the mute ends: on each reminder slot and at least once a minute (one
// manager-level delivery loop, running only while some open incident needs
// it). A first alert that failed on every channel (429, 5xx, transport) is
// resent in full by the same loop after 1m, 2m, then every 5m while the
// incident is open; a failed message edit is retried the same way (the
// shown text is only recorded once an edit succeeded; a Telegram 400 is
// final). An incident whose first alert was never delivered gets neither
// reminders nor a recovery message. Once the first alert was delivered, its recovery is
// always sent, even if the root is muted later; reminders still respect the
// mute.
//
// If Store.CreateIncident fails, a minimal rule-based alert listing the
// grouped alerts is still sent (alerts must never depend on storage) and the
// incident is not tracked further.
package incident

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
)

// MaxAlertsPerIncident caps Incident.Alerts (one entry per alert key).
const MaxAlertsPerIncident = 50

// Deps are the Manager's dependencies.
type Deps struct {
	Store        Store
	Notifiers    []domain.Notifier
	Analyzer     domain.Analyzer // nil => no AI (same as disabled)
	Snapshotters map[string]domain.Snapshotter
	Targets      []config.Target // for depends_on
	Config       config.IncidentConfig
	// Rules and Intervals size the re-confirmation window after a restart
	// (RestoreGraceFor) when RestoreGrace is not set.
	Rules     []config.Rule
	Intervals config.Intervals
	AIDelay   time.Duration
	Mute      *notify.Mute // nil => never muted
	Now       func() time.Time
	Logger    *slog.Logger

	// Optional tuning (zero => default).
	SnapshotTimeout  time.Duration // per snapshotter, default 2s
	StoreTimeout     time.Duration // per store call / query group, default 3s
	SendTimeout      time.Duration // per notifier call, default 10s
	AnalyzeTimeout   time.Duration // per Analyze call, default 90s
	FirstAlertBudget time.Duration // max wait for the context before the first alert, default 1s
	RestoreGrace     time.Duration // re-confirmation window after Restore, default RestoreGraceFor(Rules, Intervals)
	MaxPending       int           // max concurrent background analyses, default 4
	AttachCoalesce   time.Duration // delay before rebuilding the context after an attach, default 2s
	// After returns a channel that fires after d (default time.After);
	// injectable so the post-detection window can be tested with a fake
	// clock.
	After func(d time.Duration) <-chan time.Time
}

// Store is the part of domain.Store the incident Manager uses
// (*storage.SQLite implements it).
type Store interface {
	CreateIncident(ctx context.Context, inc domain.Incident) (int64, error)
	UpdateIncident(ctx context.Context, inc domain.Incident) error
	GetIncident(ctx context.Context, id int64) (domain.Incident, error)
	OpenIncidents(ctx context.Context) ([]domain.Incident, error)
	SaveContext(ctx context.Context, ic domain.IncidentContext) error
	LoadContext(ctx context.Context, incidentID int64) (domain.IncidentContext, error)
	Resolutions(ctx context.Context, incidentID int64) ([]domain.Resolution, error)

	// Evidence queries used to build the analysis context.
	ChangesBetween(ctx context.Context, targets []string, from, to time.Time) ([]domain.ChangeEvent, error)
	Baseline(ctx context.Context, target, metric string, labels map[string]string, at time.Time) (domain.Baseline, error)
	SimilarIncidents(ctx context.Context, sig domain.IncidentSignature, excludeID int64, limit int) ([]domain.SimilarIncident, error)
	LatestMetrics(ctx context.Context, target string) ([]domain.Metric, error)
	SeriesLabels(ctx context.Context, target, metric string) ([]map[string]string, error)
	MetricSeries(ctx context.Context, target, metric string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error)
	MetricSeriesFor(ctx context.Context, target, metric string, labels map[string]string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error)
	RecentLogs(ctx context.Context, target string, since time.Time, limit int) ([]domain.LogEvent, error)
}

type activeAlert struct {
	ev        domain.AlertEvent
	confirmed bool // false for alerts reloaded by Restore until the engine fires them again
}

// state is the in-memory view of an incident. Its mutable fields are grouped
// by concern; the comment on each group names the lock that guards it.
//
// lid and created are set by Manager.newState and never reassigned (created
// is closed exactly once, under Manager.mu, when CreateIncident has
// finished). Everything else is guarded by Manager.mu, which is never held
// across I/O. All store writes of the incident row and all message edits run
// on the incident's single ioWorker goroutine, so they need no lock of their
// own.
type state struct {
	lid     int64         // immutable: local id (key of Manager.open), creation order
	created chan struct{} // immutable: closed once CreateIncident finished

	// Record (guarded by Manager.mu): the incident row and its alerts.
	inc        domain.Incident         // inc.ID == 0 until created in the store
	failed     bool                    // CreateIncident failed: untracked
	active     map[string]*activeAlert // firing alerts by key
	mergedInto *state                  // survivor this incident was merged into
	version    int                     // bumped on every persisted-field change
	persisted  int                     // last version written to the store

	msgs   delivery      // guarded by Manager.mu
	ctx    contextState  // guarded by Manager.mu
	post   postWindow    // guarded by Manager.mu (ch is closed under it)
	ai     analysisState // guarded by Manager.mu
	worker ioWorker      // guarded by Manager.mu (coalescing flags and queued jobs)
	remind reminders     // guarded by Manager.mu (stop is closed under it)
}

// firstState is the lifecycle of an incident's first alert.
type firstState int

const (
	// firstPending: not decided yet (openNew decides once the context is
	// built or FirstAlertBudget elapsed).
	firstPending firstState = iota
	// firstHeld: withheld because the root cause is muted; the delivery
	// loop sends it in full once the mute ends.
	firstHeld
	// firstSending: a send was claimed and is in flight (it never goes out
	// twice).
	firstSending
	// firstDelivered: it reached at least one channel (or, after a restart,
	// is assumed to have).
	firstDelivered
	// firstRetrying: every channel failed (429, 5xx, transport); the
	// delivery loop resends it in full with backoff while the incident is
	// open.
	firstRetrying
)

// delivery is where the first alert went and what it currently shows.
type delivery struct {
	first    firstState
	sentTo   map[string]bool // notifiers that delivered the first alert
	attempts int             // failed first-alert sends in a row (firstRetrying)
	retryAt  time.Time       // earliest next first-alert send (firstRetrying)
	lastText string          // text the tracked messages are known to show

	// editFailed: the last edit of the tracked messages failed (not a
	// permanent 400), so lastText is stale; the delivery loop kicks the
	// worker again at editRetryAt.
	editFailed   bool
	editAttempts int
	editRetryAt  time.Time

	// announced is the severity of the firing alerts the chats were last
	// notified about with a new message (an edit does not notify anyone):
	// set by the first alert and by an escalation, lowered again once no
	// critical alert is firing (see escalate.go).
	announced          domain.Severity
	escalationAttempts int       // failed escalation sends in a row
	escalationRetryAt  time.Time // earliest next escalation send
	escalating         bool      // an escalation send is in flight: announced is only a claim
}

// undelivered reports whether the first alert is known not to have reached
// anyone (held by a mute or failed everywhere): such an incident gets
// neither reminders nor a recovery message.
func (d *delivery) undelivered() bool {
	return d.first == firstHeld || d.first == firstRetrying
}

// retryDelay is the backoff after the n-th consecutive failed delivery
// (n >= 1): 1m, 2m, then every 5m.
func retryDelay(n int) time.Duration {
	switch {
	case n <= 1:
		return time.Minute
	case n == 2:
		return 2 * time.Minute
	default:
		return 5 * time.Minute
	}
}

// contextState is the frozen analysis context and its generation. gen is
// bumped (bumpGen) when the involved targets change (attach of a new member,
// re-root, merge) so stale builds and analyses are discarded.
type contextState struct {
	ic      domain.IncidentContext           // context of generation gen (or a provisional one)
	ready   bool                             // ic is built for the current gen
	gen     int                              // current generation
	snaps   map[string][]domain.EvidenceItem // successful snapshot evidence by target, reused by rebuilds
	rebuild passState                        // coalesced context rebuilds after attach
}

// postWindow is the post-detection metric window.
type postWindow struct {
	detectedAt time.Time             // when the incident was opened (window start)
	done       bool                  // captured (or not applicable)
	ch         chan struct{}         // closed when done becomes true
	items      []domain.EvidenceItem // captured evidence, appended to every later context
}

// analysisState is the automatic AI analysis.
type analysisState struct {
	// pass coalesces schedules: running while an analysis goroutine is
	// waiting/running; dirty when the generation changed after the running
	// pass captured its context (that result is stale: run again).
	pass     passState
	schedGen int    // gen for which an analysis was started (-1 none)
	text     string // rendered AI analysis appended to the message
}

// bumpGen starts a new context generation: the context must be rebuilt, the
// shown analysis no longer applies and a running analysis becomes stale.
// Caller holds Manager.mu.
func (st *state) bumpGen() {
	st.ctx.gen++
	st.ctx.ready = false
	st.ai.text = ""
	st.ai.pass.touch()
}

// Manager turns AlertEvents into incidents and notifications.
type Manager struct {
	d   Deps                // immutable after NewManager (defaults applied)
	log *slog.Logger        // immutable
	dep map[string][]string // immutable: direct depends_on

	// mu guards open, nextLID and every mutable field of each state (see
	// state). It is held only for in-memory transitions, never across I/O.
	mu      sync.Mutex
	open    map[int64]*state // guarded by mu; open incidents by lid
	nextLID int64            // guarded by mu
	// heldLoop is true while the delivery loop (held / failed first alerts and
	// escalations, failed edits) runs (guarded by mu).
	heldLoop bool

	wg      sync.WaitGroup     // background I/O and analyses (Wait)
	sweepWG sync.WaitGroup     // restore grace timers (Shutdown only)
	sem     chan struct{}      // bounds concurrent background analyses (MaxPending)
	base    context.Context    // cancelled by Shutdown; parent of analyses and grace timers
	cancel  context.CancelFunc // cancels base
}

// NewManager builds a Manager. It performs no I/O; call Restore to reload
// open incidents after a restart.
func NewManager(d Deps) *Manager {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.SnapshotTimeout <= 0 {
		d.SnapshotTimeout = 2 * time.Second
	}
	if d.StoreTimeout <= 0 {
		d.StoreTimeout = 3 * time.Second
	}
	if d.SendTimeout <= 0 {
		d.SendTimeout = 10 * time.Second
	}
	if d.AnalyzeTimeout <= 0 {
		d.AnalyzeTimeout = 90 * time.Second
	}
	if d.FirstAlertBudget <= 0 {
		d.FirstAlertBudget = time.Second
	}
	if d.RestoreGrace <= 0 {
		d.RestoreGrace = RestoreGraceFor(d.Rules, d.Intervals)
	}
	if d.MaxPending <= 0 {
		d.MaxPending = 4
	}
	if d.AttachCoalesce <= 0 {
		d.AttachCoalesce = 2 * time.Second
	}
	if d.After == nil {
		d.After = time.After
	}
	dep := map[string][]string{}
	for _, t := range d.Targets {
		dep[t.Name] = append([]string(nil), t.DependsOn...)
	}
	base, cancel := context.WithCancel(context.Background())
	return &Manager{
		d:      d,
		log:    d.Logger,
		dep:    dep,
		open:   map[int64]*state{},
		sem:    make(chan struct{}, d.MaxPending),
		base:   base,
		cancel: cancel,
	}
}

func (m *Manager) now() time.Time { return m.d.Now() }

// Wait blocks until all background work (persistence, edits, recoveries,
// analyses) has finished. Restore grace timers are not waited for.
func (m *Manager) Wait() { m.wg.Wait() }

// Shutdown cancels pending analyses and grace timers and waits for
// background work (bounded by ctx).
func (m *Manager) Shutdown(ctx context.Context) error {
	m.cancel()
	done := make(chan struct{})
	go func() { m.sweepWG.Wait(); m.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("incident manager shutdown: %w", ctx.Err())
	}
}

func (m *Manager) newState(inc domain.Incident) *state {
	m.nextLID++
	return &state{
		lid:     m.nextLID,
		inc:     inc,
		created: make(chan struct{}),
		active:  map[string]*activeAlert{},
		msgs:    delivery{first: firstPending, sentTo: map[string]bool{}},
		ai:      analysisState{schedGen: -1},
		post:    postWindow{detectedAt: m.now(), ch: make(chan struct{})},
		remind:  reminders{stop: make(chan struct{})},
	}
}

// markPostDone marks the post-detection window as handled. Caller holds m.mu.
func (st *state) markPostDone() bool {
	if st.post.done {
		return false
	}
	st.post.done = true
	close(st.post.ch)
	return true
}

// OpenIncidents returns a snapshot of the in-memory open incidents (for
// /status), oldest first. Incidents still being created are omitted.
func (m *Manager) OpenIncidents() []domain.Incident {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.Incident, 0, len(m.open))
	for _, lid := range m.sortedLIDs() {
		if st := m.open[lid]; st.inc.ID != 0 {
			out = append(out, cloneIncident(st.inc))
		}
	}
	return out
}

// Handle processes one AlertEvent from the rule engine. It is safe for
// concurrent use; it blocks only on the first alert of a new incident.
func (m *Manager) Handle(ctx context.Context, ev domain.AlertEvent) error {
	switch ev.State {
	case domain.AlertFiring:
		return m.handleFiring(ctx, ev)
	case domain.AlertResolved:
		m.handleResolved(ev)
		return nil
	default:
		return fmt.Errorf("incident: unknown alert state %q", ev.State)
	}
}

func (m *Manager) sortedLIDs() []int64 {
	ids := make([]int64, 0, len(m.open))
	for id := range m.open {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func cloneIncident(inc domain.Incident) domain.Incident {
	inc.Impacted = slices.Clone(inc.Impacted)
	inc.Alerts = slices.Clone(inc.Alerts)
	inc.Messages = slices.Clone(inc.Messages)
	if inc.ResolvedAt != nil {
		t := *inc.ResolvedAt
		inc.ResolvedAt = &t
	}
	return inc
}
