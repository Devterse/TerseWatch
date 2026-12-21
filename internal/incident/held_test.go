package incident

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

// fireNextAfter waits until the clock has an unfired After(d) call, sets the
// clock to at and fires it. Timers are told apart by duration (the held loop
// always asks for heldCheckEvery).
func (c *remindClock) fireNextAfter(t *testing.T, d time.Duration, at time.Time, fired map[int]bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		for i, w := range c.waiters {
			if w.d == d && !fired[i] {
				fired[i] = true
				c.now = at
				c.mu.Unlock()
				w.ch <- at
				return
			}
		}
		c.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("no pending After(%v)", d)
		}
		time.Sleep(time.Millisecond)
	}
}

func kinds(sends []domain.AlertMessage, k domain.MessageKind) []domain.AlertMessage {
	var out []domain.AlertMessage
	for _, s := range sends {
		if s.Kind == k {
			out = append(out, s)
		}
	}
	return out
}

// waitKind polls until n messages of kind k were sent.
func waitKind(t *testing.T, n *testutil.EditableNotifier, k domain.MessageKind, want int) []domain.AlertMessage {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := kinds(n.Sends(), k)
		if len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s sends = %d, want %d: %+v", k, len(got), want, n.Sends())
		}
		time.Sleep(time.Millisecond)
	}
}

// R3 F1: "현재:" shows the newest stored value of the alert's series, not
// the value at detection (the engine reports a firing alert only once).
func TestReminderShowsLatestStoredValue(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	mustHandle(t, e.m, connFire(97)) // detection value
	e.store.mu.Lock()
	e.store.latest["main-db"] = []domain.Metric{
		{Target: "main-db", Name: "mysql.connections_usage_percent", Value: 86, At: t0.Add(119 * time.Minute)},
		{Target: "main-db", Name: "mysql.threads_running", Value: 3, At: t0.Add(119 * time.Minute)},
	}
	e.store.mu.Unlock()
	clk.waitFor(t, 1)
	clk.advance(t0.Add(2*time.Hour), 0)
	got := waitReminders(t, e.tg, 1)[0]
	if !strings.Contains(got.Text, "현재: mysql.connections_usage_percent 86% > 85%") {
		t.Fatalf("reminder must show the latest stored value (86%%), got %q", got.Text)
	}
}

// R3 F5: unconfirmed restored alerts are neither shown nor counted.
func TestReminderSkipsUnconfirmedRestoredAlerts(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	mustHandle(t, e.m, connFire(97))
	mustHandle(t, e.m, fire("terselog", "target_down"))
	clk.waitFor(t, 1)
	_ = e.m.Shutdown(context.Background())

	clk2 := newRemindClock()
	clk2.Set(t0.Add(time.Hour))
	m2 := NewManager(Deps{
		Store: e.store, Notifiers: []domain.Notifier{e.tg}, Targets: testTargets(),
		Now: clk2.Now, After: clk2.After, RestoreGrace: 5 * time.Hour,
		Config: config.IncidentConfig{RemindEvery: config.Duration(2 * time.Hour)},
	})
	defer m2.Shutdown(context.Background())
	if err := m2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	clk2.waitFor(t, 1)
	mustHandle(t, m2, fire("terselog", "target_down")) // only the impact is re-confirmed
	clk2.advance(t0.Add(2*time.Hour), 0)
	got := waitReminders(t, e.tg, 1)[0]
	if !strings.Contains(got.Text, "현재: terselog 응답 없음") || strings.Contains(got.Text, "외 ") || strings.Contains(got.Text, "97%") {
		t.Fatalf("reminder must show only confirmed alerts: %q", got.Text)
	}
}

// slowFirstSnap blocks the first context build (openNew) until its timeout.
type slowFirstSnap struct{ n atomic.Int32 }

func (s *slowFirstSnap) Snapshot(ctx context.Context) (domain.Evidence, error) {
	if s.n.Add(1) == 1 {
		<-ctx.Done()
	}
	return domain.Evidence{Target: "terselog"}, nil
}

// reRootDuringBudget opens terselog's incident and re-roots it to main-db
// while openNew still waits for its context (FirstAlertBudget).
func reRootDuringBudget(t *testing.T, mute func(e *env)) *env {
	t.Helper()
	e := newEnv(t, func(d *Deps) {
		d.Analyzer = nil
		d.Snapshotters = map[string]domain.Snapshotter{"terselog": &slowFirstSnap{}}
		d.FirstAlertBudget = 300 * time.Millisecond
		d.SnapshotTimeout = 400 * time.Millisecond
	})
	mute(e)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.m.Handle(context.Background(), fire("terselog", "target_down"))
	}()
	time.Sleep(50 * time.Millisecond)
	if err := e.m.Handle(context.Background(), fire("main-db", "target_down")); err != nil {
		t.Fatal(err)
	}
	<-done
	e.m.Wait()
	if inc := e.store.incident(1); inc.RootCause != "main-db" {
		t.Fatalf("setup: incident not re-rooted: %+v", inc)
	}
	return e
}

// R4 F1: a muted dependent re-rooted to an unmuted root during the budget
// must still alert (the decision uses the current root).
func TestReRootDuringBudgetToUnmutedRootAlerts(t *testing.T) {
	e := reRootDuringBudget(t, func(e *env) { e.mute.MuteTarget("terselog", time.Hour) })
	first := kinds(e.tg.Sends(), domain.MsgIncident)
	if len(first) != 1 || !strings.Contains(first[0].Text, "main-db") {
		t.Fatalf("root main-db is unmuted: one first alert expected, got %+v", e.tg.Sends())
	}
}

// R4 F1 mirror: an unmuted dependent re-rooted to a muted root during the
// budget must not alert.
func TestReRootDuringBudgetToMutedRootHolds(t *testing.T) {
	e := reRootDuringBudget(t, func(e *env) { e.mute.MuteTarget("main-db", time.Hour) })
	if n := len(e.tg.Sends()); n != 0 {
		t.Fatalf("root main-db is muted but %d message(s) were sent: %+v", n, e.tg.Sends())
	}
}

// heldEnv opens a main-db incident under a target mute, with the injectable
// clock driving reminders and the held loop.
func heldEnv(t *testing.T, every time.Duration) (*env, *remindClock) {
	t.Helper()
	clk := newRemindClock()
	e := newEnv(t, func(d *Deps) {
		reminderDeps(clk, every)(d)
		d.Analyzer = nil
	})
	e.mute.MuteTarget("main-db", time.Hour) // the env's mute clock is fixed: muted until unmuted
	mustHandle(t, e.m, connFire(97))
	if n := len(e.tg.Sends()); n != 0 {
		t.Fatalf("muted root: first alert must be held, sends=%+v", e.tg.Sends())
	}
	return e, clk
}

// Policy 3a: a held first alert is sent in full once the mute ends (held
// loop, at most a minute later), tracked, with the AI analysis; recovery
// then replies to it.
func TestHeldFirstAlertSentAfterUnmute(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, func(d *Deps) {
		ai := d.Analyzer
		reminderDeps(clk, 0)(d)
		d.Analyzer = ai // AI on
	})
	ai := e.ai
	e.mute.MuteFor(time.Hour)
	mustHandle(t, e.m, connFire(97))
	fired := map[int]bool{}
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(time.Minute), fired) // still muted
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(2*time.Minute), fired)
	e.m.Wait()
	if n := len(e.tg.Sends()); n != 0 {
		t.Fatalf("still muted: nothing may be sent, got %+v", e.tg.Sends())
	}

	e.mute.Unmute()
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(3*time.Minute), fired)
	first := waitKind(t, e.tg, domain.MsgIncident, 1)[0]
	e.m.Wait()
	if !strings.HasPrefix(first.Text, "🚨 인시던트 #1") || first.ReplyTo != 0 {
		t.Fatalf("held first alert must be the full first alert: %+v", first)
	}
	if inc := e.store.incident(1); len(inc.Messages) != 1 {
		t.Fatalf("released first alert must be tracked (refs persisted): %+v", inc.Messages)
	}
	if len(ai.Calls()) != 1 {
		t.Fatalf("AI analysis must run after the held alert went out (calls=%d)", len(ai.Calls()))
	}
	mustHandle(t, e.m, resolve("main-db", "db_conn_high", t0.Add(10*time.Minute)))
	rec := kinds(e.tg.Sends(), domain.MsgRecovery)
	if len(rec) != 1 || rec[0].ReplyTo != 1 {
		t.Fatalf("recovery must reply to the released first alert: %+v", rec)
	}
	if n := len(kinds(e.tg.Sends(), domain.MsgIncident)); n != 1 {
		t.Fatalf("first alert must be sent once, got %d", n)
	}
}

// Policy 3a: a reminder slot also releases a held first alert (instead of
// the reminder).
func TestHeldFirstAlertReleasedOnReminderSlot(t *testing.T) {
	e, clk := heldEnv(t, 2*time.Hour)
	e.mute.UnmuteTarget("main-db")
	fired := map[int]bool{}
	clk.fireNextAfter(t, 2*time.Hour, t0.Add(2*time.Hour), fired)
	waitKind(t, e.tg, domain.MsgIncident, 1)
	e.m.Wait()
	if n := len(reminderSends(e.tg)); n != 0 {
		t.Fatalf("the slot released the first alert; no reminder expected, got %d", n)
	}
	clk.fireNextAfter(t, 2*time.Hour, t0.Add(4*time.Hour), fired)
	got := waitReminders(t, e.tg, 1)[0]
	if got.ReplyTo != 1 {
		t.Fatalf("later reminders reply to the released first alert: %+v", got)
	}
}

// Policy 3b: never reminders or a recovery for a first alert that was never
// delivered.
func TestHeldFirstAlertNoRemindersNoRecovery(t *testing.T) {
	e, clk := heldEnv(t, 2*time.Hour)
	fired := map[int]bool{}
	clk.fireNextAfter(t, 2*time.Hour, t0.Add(2*time.Hour), fired)
	clk.fireNextAfter(t, 2*time.Hour, t0.Add(4*time.Hour), fired)
	expectReminders(t, e.m, e.tg, 0)
	mustHandle(t, e.m, resolve("main-db", "db_conn_high", t0.Add(5*time.Hour)))
	if len(e.tg.Sends()) != 0 {
		t.Fatalf("never-delivered incident: no reminder or recovery, got %+v", e.tg.Sends())
	}
	if inc := e.store.incident(1); inc.Status != domain.IncidentResolved {
		t.Fatalf("incident must still be recorded and resolved: %+v", inc)
	}
}

// Policy 3c (intentionally replaces the old "muted root suppresses
// recovery" expectation): once the first alert was delivered, its recovery
// is always sent, even if the root is muted later. Reminders stay muted.
func TestDeliveredIncidentRecoverySentDespiteLaterMute(t *testing.T) {
	for _, global := range []bool{false, true} {
		e := newEnv(t, nil)
		mustHandle(t, e.m, fire("main-db", "target_down"))
		if global {
			e.mute.MuteFor(time.Hour)
		} else {
			e.mute.MuteTarget("main-db", time.Hour)
		}
		mustHandle(t, e.m, resolve("main-db", "target_down", t0.Add(time.Minute)))
		rec := kinds(e.tg.Sends(), domain.MsgRecovery)
		if len(rec) != 1 || rec[0].ReplyTo != 1 {
			t.Fatalf("global=%v: recovery of a delivered alert must be sent: %+v", global, e.tg.Sends())
		}
	}
}

// A restored incident without refs (all channels editable) was never
// delivered: it is held, sent once re-confirmed, and gets no recovery if it
// is auto-resolved unconfirmed.
func TestRestoredUndeliveredIncidentIsHeld(t *testing.T) {
	for _, confirm := range []bool{true, false} {
		e, _ := heldEnv(t, 0)
		_ = e.m.Shutdown(context.Background())
		clk2 := newRemindClock()
		m2 := NewManager(Deps{
			Store: e.store, Notifiers: []domain.Notifier{e.tg}, Targets: testTargets(),
			Now: clk2.Now, After: clk2.After, RestoreGrace: time.Hour,
		})
		if err := m2.Restore(context.Background()); err != nil {
			t.Fatal(err)
		}
		fired := map[int]bool{}
		if confirm {
			mustHandle(t, m2, connFire(98))
			clk2.fireNextAfter(t, heldCheckEvery, t0.Add(time.Minute), fired)
			waitKind(t, e.tg, domain.MsgIncident, 1)
		} else {
			clk2.fireNextAfter(t, heldCheckEvery, t0.Add(time.Minute), fired) // unconfirmed: still held
			m2.Wait()
			m2.ReconcileRestored(context.Background())
			m2.Wait()
			if len(e.tg.Sends()) != 0 {
				t.Fatalf("unconfirmed never-delivered incident: nothing may be sent, got %+v", e.tg.Sends())
			}
		}
		_ = m2.Shutdown(context.Background())
	}
}

// R3 F2: a merge that moves StartedAt earlier never brings the next reminder
// closer than RemindEvery to the previous one.
func TestReminderSpacingAfterMergeMovesStartEarlier(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	app := fire("terselog", "target_down") // #1 starts at t0
	mustHandle(t, e.m, app)
	adm := fire("admin", "target_down") // #2 starts 1h50m earlier
	adm.Since, adm.At = t0.Add(-110*time.Minute), t0.Add(-110*time.Minute)
	mustHandle(t, e.m, adm)
	clk.waitFor(t, 2)
	clk.advance(t0.Add(2*time.Hour), 0) // #1's 2h reminder
	waitReminders(t, e.tg, 1)
	w := clk.waitFor(t, 3)
	if w[2] != 2*time.Hour {
		t.Fatalf("setup: next wait = %v", w[2])
	}

	mustHandle(t, e.m, fire("main-db", "target_down")) // re-root #1, merge #2: start t0-1h50m
	if e.store.incident(2).Status != domain.IncidentMerged {
		t.Fatal("setup: #2 must be merged")
	}
	clk.advance(t0.Add(4*time.Hour), 2) // the slot armed before the merge
	waitReminders(t, e.tg, 2)
	w = clk.waitFor(t, 4)
	// Next slot on the new schedule: t0-1h50m + 3·2h = t0+4h10m would be
	// only 10m later; t0+6h10m is the first one >= 4h + 2h.
	if w[3] < 2*time.Hour {
		t.Fatalf("next reminder only %v after the previous one (RemindEvery 2h)", w[3])
	}
	if w[3] != 2*time.Hour+10*time.Minute {
		t.Fatalf("next wait = %v, want 2h10m (slot aligned to the new start)", w[3])
	}
}

// Telegram implements the optional chatLister used by sendReplies.
var _ chatLister = (*notify.Telegram)(nil)

// multiChat is an editable notifier fanning out to two chats; sends to
// failChat fail, like Telegram's partial failure (refs only for the others).
type multiChat struct {
	mu       sync.Mutex
	chats    []int64
	failChat int64
	nextID   int64
	sends    []domain.AlertMessage
}

func (n *multiChat) Name() string     { return "telegram" }
func (n *multiChat) ChatIDs() []int64 { return slices.Clone(n.chats) }
func (n *multiChat) Send(ctx context.Context, msg domain.AlertMessage) error {
	_, err := n.SendTracked(ctx, msg)
	return err
}

func (n *multiChat) SendTracked(_ context.Context, msg domain.AlertMessage) ([]domain.MessageRef, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	chats := n.chats
	if msg.ChatID != 0 {
		chats = []int64{msg.ChatID}
	}
	var refs []domain.MessageRef
	var err error
	for _, c := range chats {
		if c == n.failChat {
			err = errors.New("chat unavailable")
			continue
		}
		m := msg
		m.ChatID = c
		n.sends = append(n.sends, m)
		n.nextID++
		refs = append(refs, domain.MessageRef{Channel: n.Name(), ChatID: c, MessageID: n.nextID})
	}
	return refs, err
}

func (n *multiChat) Edit(context.Context, domain.MessageRef, domain.AlertMessage) error { return nil }

func (n *multiChat) setFail(c int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.failChat = c
}

func (n *multiChat) reminders() []domain.AlertMessage {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []domain.AlertMessage
	for _, s := range n.sends {
		if s.Kind == domain.MsgReminder {
			out = append(out, s)
		}
	}
	return out
}

// R3 F4: a chat whose first alert failed gets reminders as plain messages;
// the other chat gets replies.
func TestReminderReachesChatWithoutFirstAlertRef(t *testing.T) {
	clk := newRemindClock()
	tg := &multiChat{chats: []int64{-100, -200}, failChat: -200}
	e := newEnv(t, func(d *Deps) {
		reminderDeps(clk, 2*time.Hour)(d)
		d.Notifiers = []domain.Notifier{tg}
	})
	mustHandle(t, e.m, connFire(97))
	if inc := e.store.incident(1); len(inc.Messages) != 1 || inc.Messages[0].ChatID != -100 {
		t.Fatalf("setup: only chat -100 has a ref: %+v", inc.Messages)
	}
	tg.setFail(0)
	clk.waitFor(t, 1)
	clk.advance(t0.Add(2*time.Hour), 0)
	deadline := time.Now().Add(2 * time.Second)
	for len(tg.reminders()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	e.m.Wait()
	got := map[int64]int64{}
	for _, r := range tg.reminders() {
		got[r.ChatID] = r.ReplyTo
	}
	if len(tg.reminders()) != 2 || got[-100] != 1 || got[-200] != 0 {
		t.Fatalf("want a reply in -100 and a plain message in -200, got %+v", tg.reminders())
	}
	if _, ok := got[-200]; !ok {
		t.Fatalf("chat -200 got no reminder: %+v", tg.reminders())
	}
}
