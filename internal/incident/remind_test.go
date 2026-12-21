package incident

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

// remindClock is a settable clock whose After returns one channel per call,
// so several timers (one per incident) can be fired independently.
type remindClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []remindWaiter
}

type remindWaiter struct {
	d  time.Duration
	ch chan time.Time
}

func newRemindClock() *remindClock { return &remindClock{now: t0} }

func (c *remindClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *remindClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (c *remindClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiters = append(c.waiters, remindWaiter{d: d, ch: ch})
	return ch
}

// waitFor blocks until After has been called n times in total and returns
// the requested durations.
func (c *remindClock) waitFor(t *testing.T, n int) []time.Duration {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		if len(c.waiters) >= n {
			out := make([]time.Duration, len(c.waiters))
			for i, w := range c.waiters {
				out[i] = w.d
			}
			c.mu.Unlock()
			return out
		}
		c.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("After called %d times, want %d", len(c.waiters), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// advance sets the clock to at and fires timer i (0-based After call).
func (c *remindClock) advance(at time.Time, i int) {
	c.Set(at)
	c.mu.Lock()
	ch := c.waiters[i].ch
	c.mu.Unlock()
	ch <- at
}

func (c *remindClock) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

func reminderDeps(clk *remindClock, every time.Duration) func(*Deps) {
	return func(d *Deps) {
		d.Analyzer = nil
		d.Now = clk.Now
		d.After = clk.After
		// No post-detection window: the clock's After is the reminder's only.
		d.Config = config.IncidentConfig{ChangeLookback: config.Duration(6 * time.Hour), SimilarLimit: 3, RemindEvery: config.Duration(every)}
	}
}

func reminderSends(n *testutil.EditableNotifier) []domain.AlertMessage {
	var out []domain.AlertMessage
	for _, s := range n.Sends() {
		if s.Kind == domain.MsgReminder {
			out = append(out, s)
		}
	}
	return out
}

// waitReminders polls until n reminders were sent (they are sent from
// background goroutines started by the timer).
func waitReminders(t *testing.T, n *testutil.EditableNotifier, want int) []domain.AlertMessage {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := reminderSends(n)
		if len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("reminders = %d, want %d: %+v", len(got), want, got)
		}
		time.Sleep(time.Millisecond)
	}
}

// settle lets background work started by a fired timer finish, then checks
// that no further reminder went out.
func expectReminders(t *testing.T, m *Manager, n *testutil.EditableNotifier, want int) {
	t.Helper()
	time.Sleep(30 * time.Millisecond)
	m.Wait()
	if got := reminderSends(n); len(got) != want {
		t.Fatalf("reminders = %d, want %d: %+v", len(got), want, got)
	}
}

func connFire(v float64) domain.AlertEvent {
	return domain.AlertEvent{State: domain.AlertFiring, Rule: "db_conn_high", Target: "main-db", Signal: "threshold",
		Metric: "mysql.connections_usage_percent", Value: v, Threshold: 85, Op: ">", Severity: domain.SeverityCritical, Since: t0, At: t0}
}

func TestReminderOffByDefault(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 0))
	mustHandle(t, e.m, connFire(97))
	time.Sleep(20 * time.Millisecond)
	if n := clk.calls(); n != 0 {
		t.Fatalf("remind_every=0 must not start a timer (After calls = %d)", n)
	}
	expectReminders(t, e.m, e.tg, 0)
}

func TestReminderEveryIntervalRepliesToFirstAlert(t *testing.T) {
	clk := newRemindClock()
	slack := testutil.NewNotifier("slack") // cannot edit / reply
	e := newEnv(t, func(d *Deps) {
		reminderDeps(clk, 2*time.Hour)(d)
		d.Notifiers = append(d.Notifiers, slack)
	})
	mustHandle(t, e.m, connFire(90))
	mustHandle(t, e.m, fire("terselog", "target_down")) // impact
	mustHandle(t, e.m, connFire(97))                    // latest value
	if w := clk.waitFor(t, 1); w[0] != 2*time.Hour {
		t.Fatalf("first wait = %v, want 2h", w[0])
	}
	first := e.tg.Sends()[0]

	clk.advance(t0.Add(2*time.Hour), 0)
	got := waitReminders(t, e.tg, 1)[0]
	want := "⏰ #1 2시간째 지속 중 — 원인: main-db (영향: terselog) · 현재: mysql.connections_usage_percent 97% > 85% 외 1건\n해결 방법을 남겨 주세요: /resolve 1 <메모>"
	if got.Text != want {
		t.Fatalf("reminder text =\n%s\nwant\n%s", got.Text, want)
	}
	if got.IncidentID != 1 || got.ChatID != -1 || got.ReplyTo != 1 {
		t.Fatalf("reminder must reply to the first alert (ref of %+v): %+v", first, got)
	}
	var plain []domain.AlertMessage
	for _, s := range slack.Sends() {
		if s.Kind == domain.MsgReminder {
			plain = append(plain, s)
		}
	}
	if len(plain) != 1 || plain[0].ReplyTo != 0 || plain[0].ChatID != 0 {
		t.Fatalf("channel without refs must get a plain message: %+v", plain)
	}

	// Next slot is 4h after the start, not 2h after the reminder's send.
	if w := clk.waitFor(t, 2); w[1] != 2*time.Hour {
		t.Fatalf("second wait = %v, want 2h", w[1])
	}
	if err := e.store.SaveResolution(context.Background(), domain.Resolution{IncidentID: 1, Note: "풀 20→40", At: t0}); err != nil {
		t.Fatal(err)
	}
	clk.advance(t0.Add(4*time.Hour), 1)
	got = waitReminders(t, e.tg, 2)[1]
	if !strings.HasPrefix(got.Text, "⏰ #1 4시간째 지속 중") || strings.Contains(got.Text, "/resolve") {
		t.Fatalf("4h reminder (resolution exists: no hint) = %q", got.Text)
	}
	expectReminders(t, e.m, e.tg, 2)
}

func TestNoReminderAfterRecovery(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	mustHandle(t, e.m, connFire(97))
	clk.waitFor(t, 1)
	mustHandle(t, e.m, resolve("main-db", "db_conn_high", t0.Add(time.Hour)))
	if len(recoveries(e.tg)) != 1 {
		t.Fatal("recovery expected")
	}
	clk.advance(t0.Add(2*time.Hour), 0) // the stopped timer fires anyway
	expectReminders(t, e.m, e.tg, 0)
	if n := clk.calls(); n != 1 {
		t.Fatalf("timer must not be re-armed after recovery (After calls = %d)", n)
	}
}

func TestNoReminderForMergedIncident(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	mustHandle(t, e.m, fire("terselog", "target_down")) // #1
	mustHandle(t, e.m, fire("admin", "target_down"))    // #2
	mustHandle(t, e.m, fire("main-db", "target_down"))  // re-root #1, merge #2
	if e.store.incident(2).Status != domain.IncidentMerged {
		t.Fatalf("#2 = %+v", e.store.incident(2))
	}
	clk.waitFor(t, 2)
	clk.advance(t0.Add(2*time.Hour), 0)
	clk.advance(t0.Add(2*time.Hour), 1)
	got := waitReminders(t, e.tg, 1)
	expectReminders(t, e.m, e.tg, 1)
	if got[0].IncidentID != 1 || !strings.Contains(got[0].Text, "원인: main-db (영향: terselog, admin)") {
		t.Fatalf("reminder = %+v", got[0])
	}
}

func TestReminderMutedIsSkippedNotQueued(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	mustHandle(t, e.m, connFire(97))
	clk.waitFor(t, 1)

	e.mute.MuteFor(time.Hour) // the env's mute clock is fixed at t0: muted until unmuted
	clk.advance(t0.Add(2*time.Hour), 0)
	clk.waitFor(t, 2)
	expectReminders(t, e.m, e.tg, 0)

	e.mute.Unmute()
	e.mute.MuteTarget("main-db", time.Hour) // per-target mute of the root cause
	clk.advance(t0.Add(4*time.Hour), 1)
	clk.waitFor(t, 3)
	expectReminders(t, e.m, e.tg, 0)

	e.mute.UnmuteTarget("main-db")
	clk.advance(t0.Add(6*time.Hour), 2)
	got := waitReminders(t, e.tg, 1)
	if !strings.HasPrefix(got[0].Text, "⏰ #1 6시간째") {
		t.Fatalf("muted reminders must be dropped, not sent later: %q", got[0].Text)
	}
	expectReminders(t, e.m, e.tg, 1)
}

func TestReminderAfterRestartContinuesSchedule(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	mustHandle(t, e.m, connFire(97))
	clk.waitFor(t, 1)
	if err := e.m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Down from 1h to 4h30m: the 2h and 4h reminders are missed.
	clk2 := newRemindClock()
	clk2.Set(t0.Add(4*time.Hour + 30*time.Minute))
	m2 := NewManager(Deps{
		Store: e.store, Notifiers: []domain.Notifier{e.tg}, Targets: testTargets(),
		Now: clk2.Now, After: clk2.After, RestoreGrace: time.Hour,
		Config: config.IncidentConfig{RemindEvery: config.Duration(2 * time.Hour)},
	})
	defer m2.Shutdown(context.Background())
	if err := m2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := clk2.waitFor(t, 1); w[0] != 90*time.Minute {
		t.Fatalf("after restore the next reminder is the 6h slot (wait %v, want 1h30m)", w[0])
	}
	expectReminders(t, m2, e.tg, 0) // no burst of missed reminders

	mustHandle(t, m2, connFire(98)) // re-confirmed by the engine
	clk2.advance(t0.Add(6*time.Hour), 0)
	got := waitReminders(t, e.tg, 1)[0]
	if !strings.HasPrefix(got.Text, "⏰ #1 6시간째 지속 중") || !strings.Contains(got.Text, "98%") || got.ReplyTo != 1 {
		t.Fatalf("restored reminder = %+v", got)
	}
	expectReminders(t, m2, e.tg, 1)
}

func TestReminderSkippedWhileRestoredAlertsUnconfirmed(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	mustHandle(t, e.m, connFire(97))
	clk.waitFor(t, 1)
	_ = e.m.Shutdown(context.Background())

	clk2 := newRemindClock()
	clk2.Set(t0.Add(110 * time.Minute))
	m2 := NewManager(Deps{
		Store: e.store, Notifiers: []domain.Notifier{e.tg}, Targets: testTargets(),
		Now: clk2.Now, After: clk2.After, RestoreGrace: time.Hour,
		Config: config.IncidentConfig{RemindEvery: config.Duration(2 * time.Hour)},
	})
	defer m2.Shutdown(context.Background())
	if err := m2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	clk2.waitFor(t, 1)
	clk2.advance(t0.Add(2*time.Hour), 0)
	clk2.waitFor(t, 2)
	expectReminders(t, m2, e.tg, 0)
}

func TestReminderTimerStopsOnShutdown(t *testing.T) {
	clk := newRemindClock()
	e := newEnv(t, reminderDeps(clk, 2*time.Hour))
	mustHandle(t, e.m, connFire(97))
	clk.waitFor(t, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.m.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown must stop the reminder timer: %v", err)
	}
}

func TestNextReminder(t *testing.T) {
	h := time.Hour
	for _, tc := range []struct {
		now   time.Duration
		last  int
		wantK int
	}{
		{0, 0, 1},
		{-time.Minute, 0, 1}, // start in the future (clock skew)
		{h, 0, 1},
		{2 * h, 0, 2},            // exactly on a slot that was not fired yet: the next one
		{2 * h, 1, 2},            // fired slot 1: next is 2 (4h)
		{2 * h, 2, 3},            // never re-fires a slot
		{9 * h, 0, 5},            // after a long downtime: one future slot, no burst
		{90 * time.Minute, 3, 4}, // last ahead of now (start moved later)
	} {
		k, at := nextReminder(t0, t0.Add(tc.now), 2*h, tc.last, time.Time{})
		if k != tc.wantK || !at.Equal(t0.Add(time.Duration(k)*2*h)) {
			t.Errorf("now=%v last=%d: k=%d at=%v, want k=%d", tc.now, tc.last, k, at, tc.wantK)
		}
	}
	// Previous reminder at lastAt: the next slot is at least every later,
	// aligned to the (possibly moved) start.
	for _, tc := range []struct {
		now, lastAt time.Duration
		wantK       int
	}{
		{2 * h, 2 * h, 2},                // on schedule: unchanged
		{2 * h, 2*h + 10*time.Minute, 3}, // slot 2 (4h) is < 4h10m: slot 3
		{20 * time.Minute, 2 * h, 2},     // start moved: slot 1 (2h) is too soon
		{9 * h, 2 * h, 5},                // long gap: lastAt bound inactive
		{2 * h, -50 * time.Minute, 2},    // lastAt before start
	} {
		k, _ := nextReminder(t0, t0.Add(tc.now), 2*h, 0, t0.Add(tc.lastAt))
		if k != tc.wantK {
			t.Errorf("now=%v lastAt=%v: k=%d, want %d", tc.now, tc.lastAt, k, tc.wantK)
		}
	}
}
