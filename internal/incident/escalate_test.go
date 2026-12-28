package incident

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

func warn(target, rule string) domain.AlertEvent {
	return domain.AlertEvent{State: domain.AlertFiring, Rule: rule, Target: target, Signal: "threshold", Metric: "http.tls_cert_days_left",
		Op: "<", Threshold: 14, Value: 3, Severity: domain.SeverityWarning, Since: t0, At: t0}
}

func escalations(e *env) []domain.AlertMessage { return kinds(e.tg.Sends(), domain.MsgEscalation) }

func noAI(d *Deps) { d.Analyzer = nil }

// An outage that joins an open warning incident used to change only the old
// message, which notifies nobody.
func TestCriticalJoiningWarningIncidentSendsNewMessage(t *testing.T) {
	for name, tc := range map[string]struct{ warnOn, criticalOn, line string }{
		"dependent":   {"main-db", "terselog", "root cause: main-db / impact: terselog"},
		"same target": {"terselog", "terselog", "root cause: terselog"},
		"re-root":     {"terselog", "main-db", "root cause: main-db / impact: terselog"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, noAI)
			mustHandle(t, e.m, warn(tc.warnOn, "tls_cert_expiring"))
			mustHandle(t, e.m, fire(tc.criticalOn, "target_down"))
			got := escalations(e)
			if len(got) != 1 || got[0].ReplyTo != 1 || got[0].ChatID != -1 || got[0].IncidentID != 1 {
				t.Fatalf("want one reply to the first alert, got %+v", got)
			}
			for _, want := range []string{"🚨 #1 경고에서 심각으로 바뀜", tc.line, "target_down: " + tc.criticalOn + " 응답 없음"} {
				if !strings.Contains(got[0].Text, want) {
					t.Errorf("text lacks %q:\n%s", want, got[0].Text)
				}
			}
			mustHandle(t, e.m, fire(tc.criticalOn, "target_down")) // repeat
			mustHandle(t, e.m, fire(tc.criticalOn, "container_down"))
			if n := len(escalations(e)); n != 1 {
				t.Fatalf("already critical: further alerts must stay edits, escalations = %d", n)
			}
		})
	}
}

func TestNoEscalationWithoutSeverityChange(t *testing.T) {
	e := newEnv(t, noAI)
	mustHandle(t, e.m, warn("main-db", "a"))
	mustHandle(t, e.m, warn("terselog", "b"))
	mustHandle(t, e.m, fire("cache", "target_down")) // unrelated: its own incident
	mustHandle(t, e.m, warn("cache", "c"))
	if got := escalations(e); len(got) != 0 {
		t.Fatalf("unexpected escalation: %+v", got)
	}
}

// A warning can stay open for days; each outage during it must notify.
func TestEscalationRearmedAfterCriticalResolves(t *testing.T) {
	e := newEnv(t, noAI)
	mustHandle(t, e.m, warn("main-db", "tls_cert_expiring"))
	for i := 1; i <= 2; i++ {
		mustHandle(t, e.m, fire("terselog", "target_down"))
		if n := len(escalations(e)); n != i {
			t.Fatalf("outage %d: escalations = %d", i, n)
		}
		mustHandle(t, e.m, resolve("terselog", "target_down", t0))
	}
}

func TestMutedEscalationSentAfterUnmute(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 0))
	mustHandle(t, e.m, warn("main-db", "tls_cert_expiring"))
	e.mute.MuteTarget("main-db", time.Hour)
	mustHandle(t, e.m, fire("terselog", "target_down"))
	fired := map[int]bool{}
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(time.Minute), fired)
	clk.waitFor(t, 2)
	e.m.Wait()
	if got := escalations(e); len(got) != 0 {
		t.Fatalf("muted root cause: %+v", got)
	}
	e.mute.UnmuteTarget("main-db")
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(2*time.Minute), fired)
	waitKind(t, e.tg, domain.MsgEscalation, 1)
}

func TestMutedEscalationDroppedWhenCriticalResolves(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 0))
	mustHandle(t, e.m, warn("main-db", "tls_cert_expiring"))
	e.mute.MuteTarget("main-db", time.Hour)
	mustHandle(t, e.m, fire("terselog", "target_down"))
	mustHandle(t, e.m, resolve("terselog", "target_down", t0))
	e.mute.UnmuteTarget("main-db")
	mustHandle(t, e.m, warn("terselog", "b"))
	if got := escalations(e); len(got) != 0 {
		t.Fatalf("nothing critical is firing any more: %+v", got)
	}
}

func TestFailedEscalationRetriedWithBackoff(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 0))
	mustHandle(t, e.m, warn("main-db", "tls_cert_expiring"))
	e.tg.SetSendErr(&notify.APIError{Method: "sendMessage", Code: 502, Description: "Bad Gateway"})
	mustHandle(t, e.m, fire("terselog", "target_down"))
	e.tg.SetSendErr(nil)
	mustHandle(t, e.m, warn("terselog", "b")) // another pass before the retry is due
	if got := escalations(e); len(got) != 0 {
		t.Fatalf("retry before the backoff elapsed: %+v", got)
	}
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(time.Minute), map[int]bool{})
	if got := waitKind(t, e.tg, domain.MsgEscalation, 1); got[0].ReplyTo != 1 {
		t.Fatalf("retried escalation must reply to the first alert: %+v", got)
	}
}

// The first alert of an undelivered warning incident shows the critical
// alert itself when it finally goes out: no second message.
func TestNoEscalationWhenFirstAlertAlreadyCritical(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 0))
	e.mute.MuteTarget("main-db", time.Hour)
	mustHandle(t, e.m, warn("main-db", "tls_cert_expiring"))
	mustHandle(t, e.m, fire("terselog", "target_down"))
	e.mute.UnmuteTarget("main-db")
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(time.Minute), map[int]bool{})
	waitKind(t, e.tg, domain.MsgIncident, 1)
	e.m.Wait()
	if got := escalations(e); len(got) != 0 {
		t.Fatalf("unexpected escalation: %+v", got)
	}
}

func TestEscalationAcrossRestart(t *testing.T) {
	e := newEnv(t, noAI)
	mustHandle(t, e.m, warn("main-db", "tls_cert_expiring"))
	mustHandle(t, e.m, fire("terselog", "target_down"))

	m2 := newRestarted(e, time.Hour)
	defer m2.Shutdown(context.Background())
	if err := m2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustHandle(t, m2, warn("main-db", "tls_cert_expiring"))
	mustHandle(t, m2, fire("terselog", "target_down"))
	if n := len(escalations(e)); n != 1 {
		t.Fatalf("re-confirmed after a restart: escalations = %d, want the original one", n)
	}
	mustHandle(t, m2, resolve("terselog", "target_down", t0))
	mustHandle(t, m2, fire("terselog", "target_down"))
	if n := len(escalations(e)); n != 2 {
		t.Fatalf("new outage after a restart: escalations = %d, want 2", n)
	}
}

// Merging an incident that was already announced as critical does not
// announce the same outage again.
func TestMergeOfAnnouncedCriticalDoesNotEscalate(t *testing.T) {
	e := newEnv(t, noAI)
	mustHandle(t, e.m, warn("terselog", "slow"))
	mustHandle(t, e.m, fire("admin", "target_down"))
	mustHandle(t, e.m, warn("main-db", "conns")) // root cause of both
	if inc := e.store.incident(1); inc.RootCause != "main-db" || len(inc.Impacted) != 2 {
		t.Fatalf("setup: %+v", inc)
	}
	if got := escalations(e); len(got) != 0 {
		t.Fatalf("unexpected escalation: %+v", got)
	}
}

// A restored critical alert that is not re-confirmed is dropped: the next
// outage notifies again.
func TestEscalationRearmedByReconcile(t *testing.T) {
	e := newEnv(t, noAI)
	mustHandle(t, e.m, warn("main-db", "tls_cert_expiring"))
	mustHandle(t, e.m, fire("terselog", "target_down"))
	m2 := newRestarted(e, time.Hour)
	defer m2.Shutdown(context.Background())
	if err := m2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustHandle(t, m2, warn("main-db", "tls_cert_expiring"))
	m2.ReconcileRestored(context.Background())
	mustHandle(t, m2, fire("terselog", "target_down"))
	if n := len(escalations(e)); n != 2 {
		t.Fatalf("escalations = %d, want 2", n)
	}
}

// The critical incident being merged was held by a mute, so nobody knows
// about the outage yet.
func TestMergeOfHeldCriticalEscalates(t *testing.T) {
	e := newEnv(t, noAI)
	mustHandle(t, e.m, warn("terselog", "slow"))
	e.mute.MuteTarget("admin", time.Hour)
	mustHandle(t, e.m, fire("admin", "target_down"))
	mustHandle(t, e.m, warn("main-db", "conns"))
	if n := len(escalations(e)); n != 1 {
		t.Fatalf("escalations = %d, want 1", n)
	}
}

// failingEscalation makes the escalation of one incident hang until release
// is closed, and then fail.
type failingEscalation struct {
	*testutil.EditableNotifier
	incidentID       int64
	started, release chan struct{}
}

func (n *failingEscalation) Send(ctx context.Context, msg domain.AlertMessage) error {
	if msg.Kind == domain.MsgEscalation && msg.IncidentID == n.incidentID {
		close(n.started)
		<-n.release
		return &notify.APIError{Method: "sendMessage", Code: 502, Description: "Bad Gateway"}
	}
	return n.EditableNotifier.Send(ctx, msg)
}

// The escalation of an incident fails after the incident was merged: the
// surviving one has to notify, because a merged incident sends nothing more.
func TestMergeDuringFailingEscalationStillNotifies(t *testing.T) {
	n := &failingEscalation{incidentID: 2, started: make(chan struct{}), release: make(chan struct{})}
	e := newEnv(t, func(d *Deps) {
		noAI(d)
		n.EditableNotifier = testutil.NewEditableNotifier("telegram")
		d.Notifiers = []domain.Notifier{n}
	})
	mustHandle(t, e.m, warn("terselog", "slow"))
	mustHandle(t, e.m, warn("admin", "slow"))
	if err := e.m.Handle(context.Background(), fire("admin", "target_down")); err != nil {
		t.Fatal(err)
	}
	<-n.started
	err := e.m.Handle(context.Background(), warn("main-db", "conns")) // root cause of both
	close(n.release)
	if err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	got := kinds(n.Sends(), domain.MsgEscalation)
	if len(got) != 1 || got[0].IncidentID != 1 {
		t.Fatalf("want one escalation from the surviving incident, got %+v", got)
	}
}
