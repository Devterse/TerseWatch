package incident

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

// countingNotifier counts SendTracked calls, including failed ones (the
// recording notifier only keeps successful sends).
type countingNotifier struct {
	*testutil.EditableNotifier
	calls atomic.Int32
}

func (n *countingNotifier) SendTracked(ctx context.Context, msg domain.AlertMessage) ([]domain.MessageRef, error) {
	n.calls.Add(1)
	return n.EditableNotifier.SendTracked(ctx, msg)
}

func waitCalls(t *testing.T, n *countingNotifier, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for n.calls.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("send attempts = %d, want %d", n.calls.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// deliveryEnv: fake clock driving only the delivery loop (no reminders, no
// post-detection window), AI on, every send failing with a Telegram 429.
func deliveryEnv(t *testing.T) (*env, *remindClock, *countingNotifier) {
	t.Helper()
	clk := newRemindClock()
	var cn *countingNotifier
	e := newEnv(t, func(d *Deps) {
		ai := d.Analyzer
		reminderDeps(clk, 0)(d)
		d.Analyzer = ai
		cn = &countingNotifier{EditableNotifier: d.Notifiers[0].(*testutil.EditableNotifier)}
		d.Notifiers = []domain.Notifier{cn}
	})
	e.tg.SetSendErr(&notify.APIError{Method: "sendMessage", Code: 429, Description: "Too Many Requests: retry after 35"})
	return e, clk, cn
}

// B1: a first alert that failed on every channel is resent in full by the
// delivery loop with backoff (1m, 2m, 5m, …) while the incident is open;
// once delivered it is tracked, analysed and its recovery replies to it.
func TestFailedFirstAlertRetriedWithBackoff(t *testing.T) {
	e, clk, cn := deliveryEnv(t)
	mustHandle(t, e.m, connFire(97))
	waitCalls(t, cn, 1)
	if n := len(e.tg.Sends()); n != 0 {
		t.Fatalf("send failed: nothing delivered yet, got %+v", e.tg.Sends())
	}
	if len(e.ai.Calls()) != 0 {
		t.Fatal("no AI analysis for an undelivered first alert")
	}

	fired := map[int]bool{}
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(time.Minute), fired) // retry 1 (due t0+1m), fails → due t0+3m
	waitCalls(t, cn, 2)
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(2*time.Minute), fired) // not due
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(3*time.Minute), fired) // retry 2, fails → due t0+8m
	waitCalls(t, cn, 3)
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(4*time.Minute), fired) // not due
	e.m.Wait()
	if got := cn.calls.Load(); got != 3 {
		t.Fatalf("backoff: send attempts = %d at t0+4m, want 3 (t0, +1m, +3m)", got)
	}

	e.tg.SetSendErr(nil)
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(7*time.Minute), fired) // not due (t0+8m)
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(8*time.Minute), fired)
	first := waitKind(t, e.tg, domain.MsgIncident, 1)[0]
	e.m.Wait()
	if !strings.HasPrefix(first.Text, "🚨 인시던트 #1") || first.ReplyTo != 0 {
		t.Fatalf("retried first alert must be the full first alert: %+v", first)
	}
	if got := cn.calls.Load(); got != 4 {
		t.Fatalf("send attempts = %d, want 4", got)
	}
	if inc := e.store.incident(1); len(inc.Messages) != 1 {
		t.Fatalf("retried first alert must be tracked (refs persisted): %+v", inc.Messages)
	}
	if len(e.ai.Calls()) != 1 {
		t.Fatalf("AI analysis must run once the first alert was delivered (calls=%d)", len(e.ai.Calls()))
	}
	mustHandle(t, e.m, resolve("main-db", "db_conn_high", t0.Add(10*time.Minute)))
	rec := kinds(e.tg.Sends(), domain.MsgRecovery)
	if len(rec) != 1 || rec[0].ReplyTo != 1 {
		t.Fatalf("recovery must reply to the retried first alert: %+v", rec)
	}
	if n := len(kinds(e.tg.Sends(), domain.MsgIncident)); n != 1 {
		t.Fatalf("first alert must be delivered once, got %d", n)
	}
}

// B1: an incident whose first alert never reached anyone gets no recovery
// message (and no reminder), like a held one.
func TestUndeliveredFirstAlertNoRecovery(t *testing.T) {
	e, _, cn := deliveryEnv(t)
	mustHandle(t, e.m, connFire(97))
	waitCalls(t, cn, 1)
	e.tg.SetSendErr(nil) // Telegram is back, but the retry is not due yet
	mustHandle(t, e.m, resolve("main-db", "db_conn_high", t0.Add(30*time.Second)))
	if len(e.tg.Sends()) != 0 {
		t.Fatalf("never-delivered incident: no recovery, got %+v", e.tg.Sends())
	}
	if inc := e.store.incident(1); inc.Status != domain.IncidentResolved {
		t.Fatalf("incident must still be recorded and resolved: %+v", inc)
	}
}

// A4: a failed edit is not recorded as done; the delivery loop retries it
// after the backoff with the latest text.
func TestFailedEditRetried(t *testing.T) {
	e, clk, _ := deliveryEnv(t)
	e.tg.SetSendErr(nil)
	e.tg.SetEditErr(&notify.APIError{Method: "editMessageText", Code: 502, Description: "Bad Gateway"})
	mustHandle(t, e.m, connFire(97))
	waitKind(t, e.tg, domain.MsgIncident, 1)
	waitEdits(t, e.tg, func(ed []testutil.Edit) bool {
		return len(ed) > 0 && strings.Contains(ed[len(ed)-1].Msg.Text, "DB 커넥션 고갈")
	})
	e.m.Wait()
	n := len(e.tg.Edits())

	e.tg.SetEditErr(nil)
	fired := map[int]bool{}
	// Several kicks may already have failed (backoff 1m, 2m, 5m): t0+5m is
	// due whatever the count.
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(5*time.Minute), fired)
	waitEdits(t, e.tg, func(ed []testutil.Edit) bool { return len(ed) > n })
	e.m.Wait()
	ed := e.tg.Edits()
	if !strings.Contains(ed[len(ed)-1].Msg.Text, "DB 커넥션 고갈") {
		t.Fatalf("retried edit must carry the AI analysis: %q", ed[len(ed)-1].Msg.Text)
	}
	// Settled: the next tick edits nothing and ends the loop.
	clk.fireNextAfter(t, heldCheckEvery, t0.Add(10*time.Minute), fired)
	e.m.Wait()
	time.Sleep(10 * time.Millisecond)
	if got := len(e.tg.Edits()); got != len(ed) {
		t.Fatalf("settled edit must not be repeated: %d edits, want %d", got, len(ed))
	}
	if calls := clk.calls(); calls != 2 {
		t.Fatalf("delivery loop must stop once the edit succeeded (After calls = %d)", calls)
	}
}

// A 400 (message deleted / not found) is permanent: no retry loop.
func TestPermanentEditErrorNotRetried(t *testing.T) {
	e, clk, _ := deliveryEnv(t)
	e.tg.SetSendErr(nil)
	e.tg.SetEditErr(&notify.APIError{Method: "editMessageText", Code: 400, Description: "Bad Request: message to edit not found"})
	mustHandle(t, e.m, connFire(97))
	waitEdits(t, e.tg, func(ed []testutil.Edit) bool {
		return len(ed) > 0 && strings.Contains(ed[len(ed)-1].Msg.Text, "DB 커넥션 고갈")
	})
	e.m.Wait()
	if calls := clk.calls(); calls != 0 {
		t.Fatalf("a permanent 400 must not start the retry loop (After calls = %d)", calls)
	}
}

func waitEdits(t *testing.T, n *testutil.EditableNotifier, ok func([]testutil.Edit) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok(n.Edits()) {
		if time.Now().After(deadline) {
			t.Fatalf("edits not as expected: %+v", n.Edits())
		}
		time.Sleep(time.Millisecond)
	}
}
