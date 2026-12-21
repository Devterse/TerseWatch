package incident

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

var t0 = time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

func testTargets() []config.Target {
	return []config.Target{
		{Name: "main-db", Type: config.TypeMySQL},
		{Name: "cache", Type: config.TypeRedis},
		{Name: "terselog", Type: config.TypeHTTP, DependsOn: []string{"main-db", "cache"}},
		{Name: "terselog-log", Type: config.TypeLog, DependsOn: []string{"terselog"}},
		{Name: "admin", Type: config.TypeHTTP, DependsOn: []string{"main-db"}},
	}
}

type env struct {
	store *memStore
	tg    *testutil.EditableNotifier
	ai    *fakeAnalyzer
	mute  *notify.Mute
	m     *Manager
}

func newEnv(t *testing.T, mod func(*Deps)) *env {
	t.Helper()
	e := &env{
		store: newMemStore(),
		tg:    testutil.NewEditableNotifier("telegram"),
		ai:    &fakeAnalyzer{result: domain.Analysis{Structured: true, Cause: "DB 커넥션 고갈", Confidence: domain.ConfidenceHigh, Citations: []domain.Citation{{EvidenceID: "E1", Claim: "down"}}}},
		mute:  notify.NewMute(func() time.Time { return t0 }),
	}
	d := Deps{
		Store:     e.store,
		Notifiers: []domain.Notifier{e.tg},
		Analyzer:  e.ai,
		Targets:   testTargets(),
		Config:    config.IncidentConfig{ChangeLookback: config.Duration(6 * time.Hour), MetricWindow: config.Duration(10 * time.Minute), SimilarLimit: 3},
		Mute:      e.mute,
		Now:       func() time.Time { return t0 },
		// Short coalescing window keeps attach tests fast.
		AttachCoalesce: 10 * time.Millisecond,
	}
	if mod != nil {
		mod(&d)
	}
	e.m = NewManager(d)
	t.Cleanup(func() { _ = e.m.Shutdown(context.Background()) })
	return e
}

func fire(target, rule string) domain.AlertEvent {
	return domain.AlertEvent{State: domain.AlertFiring, Rule: rule, Target: target, Signal: "down", Metric: domain.MetricUp, Severity: domain.SeverityCritical, Since: t0, At: t0, Message: target + " down"}
}

func resolve(target, rule string, at time.Time) domain.AlertEvent {
	return domain.AlertEvent{State: domain.AlertResolved, Rule: rule, Target: target, At: at}
}

func mustHandle(t *testing.T, m *Manager, ev domain.AlertEvent) {
	t.Helper()
	if err := m.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle(%s %s): %v", ev.State, ev.Target, err)
	}
	m.Wait() // background persistence / edits / recovery
}

func TestDBThenAppGroupedIntoOneIncident(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("main-db", "target_down"))
	mustHandle(t, e.m, fire("terselog", "target_down"))
	mustHandle(t, e.m, fire("terselog-log", "app_errors")) // transitive

	if n := len(e.tg.Sends()); n != 1 {
		t.Fatalf("sends = %d, want 1 (one incident)", n)
	}
	inc := e.store.incident(1)
	if inc.RootCause != "main-db" || !slices.Equal(inc.Impacted, []string{"terselog", "terselog-log"}) || len(inc.Alerts) != 3 {
		t.Fatalf("incident = %+v", inc)
	}
	if _, err := e.store.GetIncident(context.Background(), 2); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("second incident must not be created")
	}
	edits := e.tg.Edits()
	if len(edits) == 0 || !strings.Contains(edits[len(edits)-1].Msg.Text, "root cause: main-db / impact: terselog, terselog-log") {
		t.Fatalf("edits = %+v", edits)
	}
	if !strings.Contains(e.tg.Sends()[0].Text, "root cause: main-db") {
		t.Error("first alert must show root cause")
	}

	// Duplicate firing is deduped.
	mustHandle(t, e.m, fire("terselog", "target_down"))
	if len(e.store.incident(1).Alerts) != 3 {
		t.Error("duplicate firing must be ignored")
	}
}

func TestAppThenDBReRoots(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("terselog", "target_down"))
	if got := e.store.incident(1).RootCause; got != "terselog" {
		t.Fatalf("root = %s", got)
	}
	mustHandle(t, e.m, fire("main-db", "target_down"))

	inc := e.store.incident(1)
	if inc.RootCause != "main-db" || !slices.Equal(inc.Impacted, []string{"terselog"}) {
		t.Fatalf("re-root failed: %+v", inc)
	}
	if inc.Signature.RootCause != "main-db" || inc.Signature.Rule != "target_down" {
		t.Errorf("signature = %+v", inc.Signature)
	}
	if _, err := e.store.GetIncident(context.Background(), 2); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("re-root must not open a new incident")
	}
	if e.store.saveCtxN != 2 {
		t.Errorf("context must be rebuilt and saved again, saves = %d", e.store.saveCtxN)
	}
	ic, _ := e.store.LoadContext(context.Background(), 1)
	if ic.Incident.RootCause != "main-db" {
		t.Error("saved context must have the new root")
	}
	edits := e.tg.Edits()
	if len(edits) == 0 || !strings.Contains(edits[len(edits)-1].Msg.Text, "root cause: main-db / impact: terselog") {
		t.Fatalf("message not edited to new root: %+v", edits)
	}

	// Recovery only after every alert has resolved.
	mustHandle(t, e.m, resolve("main-db", "target_down", t0.Add(5*time.Minute)))
	if e.store.incident(1).Status != domain.IncidentOpen {
		t.Fatal("must stay open while terselog still fires")
	}
	mustHandle(t, e.m, resolve("terselog", "target_down", t0.Add(7*time.Minute)))
	if e.store.incident(1).Status != domain.IncidentResolved {
		t.Fatal("must resolve")
	}
}

func TestReRootMergesSeveralIncidents(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("terselog", "target_down"))
	mustHandle(t, e.m, fire("admin", "target_down"))
	mustHandle(t, e.m, fire("main-db", "target_down"))

	one, two := e.store.incident(1), e.store.incident(2)
	if one.RootCause != "main-db" || !slices.Equal(one.Impacted, []string{"terselog", "admin"}) || one.Status != domain.IncidentOpen {
		t.Fatalf("survivor = %+v", one)
	}
	if two.Status != domain.IncidentMerged || !strings.Contains(two.Summary, "#1에 병합") {
		t.Fatalf("merged = %+v", two)
	}
	// admin's alert now lives in #1: resolving all closes #1.
	mustHandle(t, e.m, resolve("terselog", "target_down", t0))
	mustHandle(t, e.m, resolve("admin", "target_down", t0))
	mustHandle(t, e.m, resolve("main-db", "target_down", t0.Add(time.Minute)))
	if e.store.incident(1).Status != domain.IncidentResolved {
		t.Fatal("survivor must resolve")
	}
	recoveries := 0
	for _, s := range e.tg.Sends() {
		if s.Kind == domain.MsgRecovery {
			recoveries++
		}
	}
	if recoveries != 1 {
		t.Errorf("recoveries = %d, want 1 (none for merged incident)", recoveries)
	}
}

func TestUnrelatedTargetsSeparateIncidents(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("main-db", "target_down"))
	mustHandle(t, e.m, fire("cache", "target_down"))
	if e.store.incident(2).RootCause != "cache" || len(e.tg.Sends()) != 2 {
		t.Fatal("cache does not depend on main-db: separate incident expected")
	}
	if got := len(e.m.OpenIncidents()); got != 2 {
		t.Errorf("open = %d", got)
	}
}

func TestAIAnalysisEditsSameMessage(t *testing.T) {
	plain := testutil.NewNotifier("webhook")
	e := newEnv(t, func(d *Deps) {
		d.AIDelay = 10 * time.Millisecond
	})
	e.m.d.Notifiers = append(e.m.d.Notifiers, plain)

	mustHandle(t, e.m, fire("main-db", "target_down"))
	e.m.Wait()

	edits := e.tg.Edits()
	if len(edits) != 1 {
		t.Fatalf("edits = %d", len(edits))
	}
	txt := edits[0].Msg.Text
	if !strings.Contains(txt, "root cause: main-db") || !strings.Contains(txt, "🤖 AI 분석") || !strings.Contains(txt, "확신도: 높음") || !strings.Contains(txt, "[E1] down") {
		t.Fatalf("edited text:\n%s", txt)
	}
	if edits[0].Ref.MessageID != 1 {
		t.Errorf("edited wrong message %+v", edits[0].Ref)
	}
	// Non-editable channel gets the analysis as a follow-up.
	ps := plain.Sends()
	if len(ps) != 2 || ps[1].Kind != domain.MsgAnalysis || !strings.Contains(ps[1].Text, "#1 🤖 AI 분석") {
		t.Fatalf("follow-up = %+v", ps)
	}
	if len(e.ai.Calls()) != 1 || len(e.ai.Calls()[0].Evidence) == 0 {
		t.Error("analyzer must receive the assembled context")
	}
}

func TestAIFailureKeepsFirstAlert(t *testing.T) {
	for name, ai := range map[string]*fakeAnalyzer{
		"error":    {err: errors.New("api 500")},
		"timeout":  {block: true},
		"disabled": {result: domain.Analysis{Disabled: true}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(d *Deps) {
				d.Analyzer = ai
				d.AnalyzeTimeout = 30 * time.Millisecond
			})
			mustHandle(t, e.m, fire("main-db", "target_down"))
			e.m.Wait()
			if len(e.tg.Sends()) != 1 {
				t.Fatal("first alert must be sent")
			}
			if len(e.tg.Edits()) != 0 {
				t.Fatal("message must be left as is")
			}
		})
	}
}

func TestShutdownCancelsPendingAnalysis(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.AIDelay = time.Hour })
	if err := e.m.Handle(context.Background(), fire("main-db", "target_down")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.m.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.ai.Calls()) != 0 {
		t.Error("analysis must not run after shutdown")
	}
}

func TestMuteSuppressesAlertsButRecords(t *testing.T) {
	e := newEnv(t, nil)
	e.mute.MuteFor(time.Hour)
	mustHandle(t, e.m, fire("main-db", "target_down"))
	e.m.Wait()
	if len(e.tg.Sends()) != 0 {
		t.Fatal("muted: nothing must be sent")
	}
	if e.store.incident(1).ID != 1 || e.store.saveCtxN != 1 {
		t.Fatal("muted: incident and context must still be recorded")
	}
	if len(e.ai.Calls()) != 0 {
		t.Error("muted: no automatic analysis")
	}
	mustHandle(t, e.m, resolve("main-db", "target_down", t0.Add(time.Minute)))
	if len(e.tg.Sends()) != 0 || e.store.incident(1).Status != domain.IncidentResolved {
		t.Fatal("muted recovery: resolved without sending")
	}
}

func TestRecoveryMessage(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("main-db", "target_down"))
	mustHandle(t, e.m, resolve("main-db", "target_down", t0.Add(12*time.Minute)))
	s := e.tg.Sends()
	if len(s) != 2 || s[1].Kind != domain.MsgRecovery {
		t.Fatalf("sends = %+v", s)
	}
	rec := s[1]
	if !strings.Contains(rec.Text, "지속 시간: 12m") || !strings.Contains(rec.Text, "/resolve 1 <메모>") {
		t.Errorf("recovery = %s", rec.Text)
	}
	if rec.ChatID != -1 || rec.ReplyTo != 1 {
		t.Errorf("recovery must reply to first alert: %+v", rec)
	}

	// With a resolution note the hint is omitted.
	mustHandle(t, e.m, fire("cache", "target_down"))
	_ = e.store.SaveResolution(context.Background(), domain.Resolution{IncidentID: 2, Note: "restart"})
	mustHandle(t, e.m, resolve("cache", "target_down", t0.Add(time.Minute)))
	last := e.tg.Sends()[len(e.tg.Sends())-1]
	if strings.Contains(last.Text, "/resolve") {
		t.Errorf("hint must be omitted: %s", last.Text)
	}

	// Unknown resolved alert is ignored.
	mustHandle(t, e.m, resolve("admin", "x", t0))
}

func TestCreateFailureStillAlerts(t *testing.T) {
	e := newEnv(t, nil)
	e.store.createErr = errors.New("disk full")
	if err := e.m.Handle(context.Background(), fire("main-db", "target_down")); err == nil {
		t.Fatal("expected error")
	}
	s := e.tg.Sends()
	if len(s) != 1 || !strings.Contains(s[0].Text, "인시던트 저장 실패") {
		t.Fatalf("fallback alert not sent: %+v", s)
	}
}

func TestNotifierFailureDoesNotBlock(t *testing.T) {
	bad := testutil.NewEditableNotifier("broken")
	bad.SetSendErr(errors.New("boom"))
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	e.m.d.Notifiers = []domain.Notifier{bad, e.tg}
	mustHandle(t, e.m, fire("main-db", "target_down"))
	if len(e.tg.Sends()) != 1 {
		t.Fatal("healthy notifier must still receive the alert")
	}
}

func TestBuildContext(t *testing.T) {
	e := newEnv(t, func(d *Deps) {
		d.SnapshotTimeout = 30 * time.Millisecond
		d.Snapshotters = map[string]domain.Snapshotter{
			"main-db": fakeSnap{ev: domain.Evidence{Items: []domain.EvidenceItem{
				{ID: "X9", Kind: domain.EvidenceLock, Summary: "lock wait 12s on orders"},
				{Kind: domain.EvidenceQuery, Summary: "SELECT ... running 30s"},
			}}},
			"terselog": fakeSnap{sleep: time.Second}, // times out
			"cache":    fakeSnap{err: errors.New("dial redis://:secret@host")},
		}
	})
	s := e.store
	s.changes = []domain.ChangeEvent{
		{Target: "terselog", Kind: domain.ChangeImageChange, At: t0.Add(-2 * time.Hour), Detail: map[string]string{"old_image": "a:v1.4.1", "new_image": "a:v1.4.2"}},
		{Target: "terselog", Kind: domain.ChangeDeploy, At: t0.Add(-7 * time.Hour)}, // outside lookback
		{Target: "cache", Kind: domain.ChangeProcessRestart, At: t0.Add(-time.Hour)},
		{Target: "admin", Kind: domain.ChangeProcessRestart, At: t0.Add(-time.Hour)}, // not involved
	}
	lw := 0.2
	s.baselines["terselog|http.p95"] = domain.Baseline{Current: 1.8, LastWeek: &lw, Unit: "s"}
	s.baselines["main-db|mysql.connections_used_percent"] = domain.Baseline{Current: 97}
	s.baselines["main-db|cpu.percent"] = domain.Baseline{Current: 50}
	s.latest["main-db"] = []domain.Metric{{Name: "mysql.uptime"}, {Name: "cpu.percent"}, {Name: "mysql.connections_used_percent"}}
	s.series["terselog|http.p95"] = []domain.MetricPoint{{At: t0.Add(-5 * time.Minute), Value: 0.2}, {At: t0, Value: 1.8}}
	s.logs["terselog"] = []domain.LogEvent{
		{Template: "timeout <n>", Message: "timeout 30", At: t0.Add(-time.Minute)},
		{Template: "timeout <n>", Message: "timeout 31", At: t0},
		{Template: "npe", Message: "NullPointerException", At: t0},
	}
	s.similar = []domain.SimilarIncident{{IncidentID: 31, Resolution: "풀 20→40", Match: domain.MatchSignature}}

	inc := domain.Incident{
		ID: 5, RootCause: "main-db", Impacted: []string{"terselog", "cache"},
		Signature: domain.IncidentSignature{RootCause: "main-db", Rule: "db_conn"},
		Alerts: []domain.AlertEvent{
			{Rule: "db_conn", Target: "main-db", Metric: "mysql.connections_used_percent", Value: 97, Threshold: 85, Op: ">"},
			{Rule: "slow", Target: "terselog", Metric: "http.p95", Value: 1.8, Threshold: 1, Op: ">"},
		},
	}
	start := time.Now()
	ic, err := e.m.BuildContext(context.Background(), inc)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Error("slow snapshotter must be bounded by SnapshotTimeout")
	}
	if len(ic.Changes) != 2 || ic.Changes[0].Kind != domain.ChangeProcessRestart || ic.Changes[1].Kind != domain.ChangeImageChange {
		t.Errorf("changes = %+v", ic.Changes)
	}
	if len(ic.Baselines) != 3 {
		t.Errorf("baselines (2 fired + cpu key metric) = %+v", ic.Baselines)
	}
	if len(ic.Similar) != 1 || len(ic.Topology) == 0 {
		t.Errorf("similar/topology missing")
	}
	// IDs sequential and priorities non-decreasing.
	prev := -1
	kinds := map[domain.EvidenceKind]int{}
	for i, it := range ic.Evidence {
		if it.ID != "E"+strconv.Itoa(i+1) {
			t.Errorf("evidence %d id = %s", i, it.ID)
		}
		if it.Priority < prev {
			t.Errorf("priority order broken at %s", it.ID)
		}
		prev = it.Priority
		kinds[it.Kind]++
		if strings.Contains(it.Summary, "secret") {
			t.Errorf("snapshot error text leaked: %s", it.Summary)
		}
	}
	want := map[domain.EvidenceKind]int{
		domain.EvidenceRule: 2, domain.EvidenceTopology: 1, domain.EvidenceChange: 2, domain.EvidenceBaseline: 3,
		domain.EvidenceMetric: 1, domain.EvidenceSimilarIncident: 1, domain.EvidenceLock: 1, domain.EvidenceQuery: 1,
		domain.EvidenceLog: 2, EvidenceSnapshotError: 2,
	}
	for k, n := range want {
		if kinds[k] != n {
			t.Errorf("kind %s: got %d want %d (all: %v)", k, kinds[k], n, kinds)
		}
	}
	if ic.Evidence[0].Kind != domain.EvidenceRule {
		t.Error("rule evidence must come first")
	}
	for _, it := range ic.Evidence {
		if it.Kind == domain.EvidenceLog && strings.HasPrefix(it.Summary, "[2회") && !strings.Contains(it.Summary, "timeout 31") {
			t.Errorf("log group must show latest line: %s", it.Summary)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.m.BuildContext(ctx, inc); err == nil {
		t.Error("cancelled ctx must error")
	}
}

func TestReanalyze(t *testing.T) {
	e := newEnv(t, nil)
	mustHandle(t, e.m, fire("main-db", "target_down"))
	e.m.Wait()
	a, ic, err := e.m.Reanalyze(context.Background(), 1)
	if err != nil || a.Cause != "DB 커넥션 고갈" || ic.Incident.ID != 1 {
		t.Fatalf("reanalyze: %v %+v", err, a)
	}
	if _, _, err := e.m.Reanalyze(context.Background(), 99); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing incident err = %v", err)
	}
	e.ai.mu.Lock()
	e.ai.err = errors.New("boom")
	e.ai.mu.Unlock()
	if _, ic, err := e.m.Reanalyze(context.Background(), 1); err == nil || ic.Incident.ID != 1 {
		t.Error("analysis failure must return error and the context")
	}
	e2 := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e2.m, fire("main-db", "target_down"))
	if a, _, err := e2.m.Reanalyze(context.Background(), 1); err != nil || !a.Disabled {
		t.Error("nil analyzer => disabled")
	}
}

func newRestarted(e *env, grace time.Duration) *Manager {
	return NewManager(Deps{
		Store: e.store, Notifiers: []domain.Notifier{e.tg}, Targets: testTargets(),
		Now: func() time.Time { return t0 }, RestoreGrace: grace, AttachCoalesce: 10 * time.Millisecond,
	})
}

func recoveries(n *testutil.EditableNotifier) []domain.AlertMessage {
	var out []domain.AlertMessage
	for _, s := range n.Sends() {
		if s.Kind == domain.MsgRecovery {
			out = append(out, s)
		}
	}
	return out
}

func TestRestoreConfirmedAlertKeepsIncident(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("main-db", "target_down"))

	m2 := newRestarted(e, time.Hour)
	defer m2.Shutdown(context.Background())
	if err := m2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Engine re-fires the same series: confirmed, no new incident/message.
	mustHandle(t, m2, fire("main-db", "target_down"))
	mustHandle(t, m2, fire("terselog", "target_down"))
	if len(e.tg.Sends()) != 1 {
		t.Fatalf("sends = %d, want only the original alert", len(e.tg.Sends()))
	}
	if e.store.incident(1).Impacted[0] != "terselog" {
		t.Fatal("restored incident must group new alerts")
	}
	m2.ReconcileRestored(context.Background())
	m2.Wait()
	if e.store.incident(1).Status != domain.IncidentOpen {
		t.Fatal("confirmed alerts must survive reconciliation")
	}
	mustHandle(t, m2, resolve("main-db", "target_down", t0))
	mustHandle(t, m2, resolve("terselog", "target_down", t0))
	if e.store.incident(1).Status != domain.IncidentResolved || len(recoveries(e.tg)) != 1 {
		t.Fatal("restored incident must resolve with a recovery message")
	}
}

func TestRestoreUnconfirmedAutoResolves(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("cache", "target_down"))

	// Condition cleared while TerseWatch was down: the new engine never
	// fires cache/target_down again. The grace timer must resolve it.
	m2 := newRestarted(e, 30*time.Millisecond)
	defer m2.Shutdown(context.Background())
	if err := m2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.store.incident(1).Status != domain.IncidentResolved || len(recoveries(e.tg)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("unconfirmed restored incident never resolved")
		}
		time.Sleep(10 * time.Millisecond)
	}
	m2.Wait()
	rec := recoveries(e.tg)
	if len(rec) != 1 || !strings.Contains(rec[0].Text, "재시작 후 다시 확인되지 않아") {
		t.Fatalf("recovery = %+v", rec)
	}
	if got := e.store.incident(1).Alerts[0].State; got != domain.AlertResolved {
		t.Errorf("alert state = %s", got)
	}
	// The next real outage of the same series must alert, not be deduped.
	mustHandle(t, m2, fire("cache", "target_down"))
	if e.store.incident(2).ID != 2 {
		t.Fatal("new outage must open a new incident")
	}
	if n := len(e.tg.Sends()); n != 3 {
		t.Fatalf("sends = %d, want alert+recovery+new alert", n)
	}
}

func TestRestoreUnconfirmedFiringNeverDropped(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("cache", "target_down"))
	m2 := newRestarted(e, time.Hour)
	defer m2.Shutdown(context.Background())
	_ = m2.Restore(context.Background())
	mustHandle(t, m2, fire("cache", "target_down"))
	if open := m2.OpenIncidents(); len(open) != 1 || open[0].ID != 1 {
		t.Fatalf("open = %+v", open)
	}
	// It is now a live, confirmed alert: its recovery is reported.
	mustHandle(t, m2, resolve("cache", "target_down", t0.Add(time.Minute)))
	if len(recoveries(e.tg)) != 1 {
		t.Fatal("confirmed restored alert must produce a recovery")
	}
}

func TestLabelledSeriesTrackedIndependently(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	disk := func(state domain.AlertState, path string) domain.AlertEvent {
		return domain.AlertEvent{State: state, Rule: "disk_almost_full", Target: "host", Metric: "disk.used_percent",
			Labels: map[string]string{"path": path}, Value: 95, Threshold: 90, Op: ">", Since: t0, At: t0}
	}
	e.m.dep["host"] = nil
	mustHandle(t, e.m, disk(domain.AlertFiring, "/"))
	mustHandle(t, e.m, disk(domain.AlertFiring, "/data"))
	inc := e.store.incident(1)
	if len(inc.Alerts) != 2 {
		t.Fatalf("alerts = %+v", inc.Alerts)
	}
	mustHandle(t, e.m, disk(domain.AlertResolved, "/"))
	if e.store.incident(1).Status != domain.IncidentOpen || len(recoveries(e.tg)) != 0 {
		t.Fatal("/data still firing: incident must stay open without recovery")
	}
	edits := e.tg.Edits()
	if len(edits) == 0 || !strings.Contains(edits[len(edits)-1].Msg.Text, "✅ disk_almost_full: host{path=/} disk.used_percent 95% > 90% (복구됨)") {
		t.Fatalf("message must show / recovered: %+v", edits)
	}
	mustHandle(t, e.m, disk(domain.AlertResolved, "/data"))
	if e.store.incident(1).Status != domain.IncidentResolved || len(recoveries(e.tg)) != 1 {
		t.Fatal("must resolve once /data recovers")
	}
}

func TestAlertsDoNotGrowOnFlaps(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("main-db", "target_down"))
	for i := 0; i < 20; i++ {
		mustHandle(t, e.m, fire("terselog", "target_down"))
		mustHandle(t, e.m, resolve("terselog", "target_down", t0))
	}
	inc := e.store.incident(1)
	if len(inc.Alerts) != 2 || inc.Status != domain.IncidentOpen {
		t.Fatalf("alerts = %d status %s", len(inc.Alerts), inc.Status)
	}

	// Cap: 60 distinct keys, oldest inactive evicted first.
	var big domain.Incident
	active := map[string]*activeAlert{}
	root := domain.AlertEvent{Rule: "r", Target: "root"}
	active[root.Key()] = &activeAlert{ev: root}
	upsertAlert(&big, root, active)
	for i := 0; i < 60; i++ {
		upsertAlert(&big, domain.AlertEvent{Rule: "r", Target: "t", Labels: map[string]string{"i": strconv.Itoa(i)}}, active)
	}
	if len(big.Alerts) != MaxAlertsPerIncident || big.Alerts[0].Target != "root" {
		t.Fatalf("cap: len %d first %s", len(big.Alerts), big.Alerts[0].Target)
	}
}

// slowEditNotifier blocks every Edit until release is closed.
type slowEditNotifier struct {
	*testutil.EditableNotifier
	release chan struct{}
}

func (s *slowEditNotifier) Edit(ctx context.Context, ref domain.MessageRef, msg domain.AlertMessage) error {
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return s.EditableNotifier.Edit(ctx, ref, msg)
}

func TestFirstAlertNotBlockedBySlowEdits(t *testing.T) {
	slow := &slowEditNotifier{EditableNotifier: testutil.NewEditableNotifier("telegram"), release: make(chan struct{})}
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	e.m.d.Notifiers = []domain.Notifier{slow}
	ctx := context.Background()
	if err := e.m.Handle(ctx, fire("main-db", "target_down")); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Handle(ctx, fire("terselog", "target_down")); err != nil { // triggers a (stuck) edit
		t.Fatal(err)
	}
	start := time.Now()
	if err := e.m.Handle(ctx, fire("cache", "target_down")); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("unrelated first alert waited %s behind a stuck edit", d)
	}
	if n := len(slow.Sends()); n != 2 {
		t.Fatalf("sends = %d", n)
	}
	close(slow.release)
	e.m.Wait()
	if len(slow.Edits()) == 0 {
		t.Fatal("attach edit must eventually happen")
	}
}

// blockingSnap ignores ctx and blocks until release is closed.
type blockingSnap struct{ release chan struct{} }

func (b blockingSnap) Snapshot(context.Context) (domain.Evidence, error) {
	<-b.release
	return domain.Evidence{}, nil
}

func TestFirstAlertProvisionalWhenContextSlow(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	e := newEnv(t, func(d *Deps) {
		d.Analyzer = nil
		d.FirstAlertBudget = 50 * time.Millisecond
		d.SnapshotTimeout = 300 * time.Millisecond
		d.StoreTimeout = 300 * time.Millisecond
		d.Snapshotters = map[string]domain.Snapshotter{"main-db": blockingSnap{release}} // ignores ctx
	})
	start := time.Now()
	if err := e.m.Handle(context.Background(), fire("main-db", "target_down")); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 250*time.Millisecond {
		t.Fatalf("first alert took %s", d)
	}
	first := e.tg.Sends()
	if len(first) != 1 || !strings.Contains(first[0].Text, "수집 중") {
		t.Fatalf("provisional first alert = %+v", first)
	}
	e.m.Wait() // BuildContext abandons the stuck snapshotter after its hard bound
	if time.Since(start) > 2*time.Second {
		t.Fatal("context build not hard-bounded")
	}
	edits := e.tg.Edits()
	if len(edits) == 0 {
		t.Fatal("provisional message must be edited with the full context")
	}
	last := edits[len(edits)-1].Msg.Text
	if strings.Contains(last, "수집 중") || !strings.Contains(last, "증거 ") {
		t.Fatalf("final text:\n%s", last)
	}
	ic, _ := e.store.LoadContext(context.Background(), 1)
	found := false
	for _, it := range ic.Evidence {
		if it.Kind == EvidenceSnapshotError && strings.Contains(it.Summary, "시간 초과") {
			found = true
		}
	}
	if !found {
		t.Error("abandoned snapshotter must be recorded as timed out")
	}
}

func TestConcurrentHandleRaceFree(t *testing.T) {
	e := newEnv(t, nil)
	targets := []string{"main-db", "cache", "terselog", "terselog-log", "admin"}
	done := make(chan struct{})
	for _, tg := range targets {
		go func() {
			defer func() { done <- struct{}{} }()
			_ = e.m.Handle(context.Background(), fire(tg, "target_down"))
		}()
	}
	for range targets {
		<-done
	}
	e.m.Wait()
	for _, tg := range targets {
		_ = e.m.Handle(context.Background(), resolve(tg, "target_down", t0))
	}
	e.m.Wait()
	if open := e.m.OpenIncidents(); len(open) != 0 {
		t.Fatalf("open = %+v", open)
	}
}
