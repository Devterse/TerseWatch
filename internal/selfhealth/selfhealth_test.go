package selfhealth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newLogger() (*slog.Logger, *syncBuf) {
	b := &syncBuf{}
	return slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})), b
}

func TestTrackerThreshold(t *testing.T) {
	tr := New(3)
	if ok, r := tr.Status(); !ok || r != "" {
		t.Fatalf("fresh tracker: %v %q", ok, r)
	}
	boom := errors.New("disk I/O error")
	tr.Record(ComponentStorage, boom)
	tr.Record(ComponentStorage, boom)
	if ok, _ := tr.Status(); !ok {
		t.Fatal("unhealthy before FailAfter")
	}
	tr.Record(ComponentStorage, nil) // success resets the count
	tr.Record(ComponentStorage, boom)
	tr.Record(ComponentStorage, boom)
	if ok, _ := tr.Status(); !ok {
		t.Fatal("success must reset consecutive failures")
	}
	tr.Record(ComponentStorage, boom)
	ok, reason := tr.Status()
	if ok || reason != "storage: disk I/O error (연속 3회 실패)" {
		t.Fatalf("status = %v %q", ok, reason)
	}
	// Another component failing does not mask storage; reason lists both, sorted.
	tr2 := New(1)
	tr2.Record(ComponentTelegram, errors.New("api error 401: Unauthorized"))
	tr2.Record(ComponentStorage, errors.New("readonly"))
	_, reason = tr2.Status()
	if reason != "storage: readonly (연속 1회 실패); telegram: api error 401: Unauthorized (연속 1회 실패)" {
		t.Fatalf("reason = %q", reason)
	}
	tr.Record(ComponentStorage, nil)
	if ok, r := tr.Status(); !ok || r != "" {
		t.Fatalf("after recovery: %v %q", ok, r)
	}
}

func TestTrackerIgnoresCanceledAndNil(t *testing.T) {
	tr := New(1)
	tr.Record(ComponentTelegram, fmt.Errorf("chat 1: %w", context.Canceled))
	if ok, _ := tr.Status(); !ok {
		t.Fatal("context.Canceled must not count")
	}
	tr.Record(ComponentTelegram, fmt.Errorf("x: %w", context.DeadlineExceeded))
	if ok, _ := tr.Status(); ok {
		t.Fatal("a timeout is a failure")
	}
	var nilT *Tracker
	nilT.Record("x", errors.New("e"))
	if ok, _ := nilT.Status(); !ok {
		t.Fatal("nil tracker must be healthy")
	}
	if err := nilT.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if New(0).failAfter != 1 {
		t.Fatal("failAfter < 1 must become 1")
	}
}

func TestTrackerRedactsAndTruncates(t *testing.T) {
	const token = "123456:SECRET-token"
	tr := New(1, WithRedact(func(s string) string { return strings.ReplaceAll(s, token, "[REDACTED]") }))
	tr.Record(ComponentTelegram, errors.New("post /bot"+token+"/sendMessage: "+strings.Repeat("x", 1000)))
	_, reason := tr.Status()
	if strings.Contains(reason, token) || !strings.Contains(reason, "[REDACTED]") {
		t.Fatalf("reason leaks token: %q", reason)
	}
	if n := len([]rune(reason)); n > maxErrRunes+40 {
		t.Fatalf("reason not truncated: %d runes", n)
	}
}

func TestTrackerLogsTransitionsOnce(t *testing.T) {
	logger, buf := newLogger()
	tr := New(2, WithLogger(logger))
	for range 10 {
		tr.Record(ComponentStorage, errors.New("disk full"))
	}
	tr.Record(ComponentStorage, nil)
	tr.Record(ComponentStorage, nil)
	out := buf.String()
	if n := strings.Count(out, "component failing"); n != 1 {
		t.Fatalf("failing logged %d times:\n%s", n, out)
	}
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "disk full") {
		t.Fatalf("missing warn: %s", out)
	}
	if n := strings.Count(out, "component recovered"); n != 1 || !strings.Contains(out, "level=INFO") {
		t.Fatalf("recovered logged %d times:\n%s", n, out)
	}
}

func waitSends(t *testing.T, n *testutil.Notifier, want int) []domain.AlertMessage {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := n.Sends(); len(s) >= want {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("got %d sends, want %d", len(n.Sends()), want)
	return nil
}

func TestTrackerNotices(t *testing.T) {
	n := testutil.NewNotifier("telegram")
	tr := New(2, WithNotifier(n))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = tr.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	// telegram failures are never announced over Telegram.
	tr.Record(ComponentTelegram, errors.New("401"))
	tr.Record(ComponentTelegram, errors.New("401"))
	tr.Record(ComponentTelegram, nil)
	tr.Record(ComponentTelegramToken, errors.New("401"))
	tr.Record(ComponentTelegramToken, errors.New("401"))
	tr.Record(ComponentTelegramToken, nil)

	tr.Record(ComponentStorage, errors.New("disk full"))
	tr.Record(ComponentStorage, errors.New("database or disk is full"))
	tr.Record(ComponentStorage, errors.New("database or disk is full")) // no second notice
	tr.Record(ComponentStorage, nil)
	sends := waitSends(t, n, 2)
	time.Sleep(20 * time.Millisecond)
	if len(n.Sends()) != 2 {
		t.Fatalf("sends = %+v", n.Sends())
	}
	want := []string{
		"⚠️ TerseWatch 자체 오류: storage — database or disk is full (알림 기록이 저장되지 않고 있습니다)",
		"✅ TerseWatch 자체 오류 해소: storage",
	}
	for i, s := range sends {
		if s.Kind != domain.MsgSelf || s.Text != want[i] || s.ChatID != 0 {
			t.Errorf("send %d = %+v, want %q", i, s, want[i])
		}
	}
}

// blockingNotifier never returns until released: Record must not block.
type blockingNotifier struct{ release chan struct{} }

func (b *blockingNotifier) Name() string { return "block" }
func (b *blockingNotifier) Send(ctx context.Context, _ domain.AlertMessage) error {
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil
}

func TestTrackerNeverBlocksOnNotices(t *testing.T) {
	b := &blockingNotifier{release: make(chan struct{})}
	defer close(b.release)
	tr := New(1, WithNotifier(b))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = tr.Run(ctx) }()
	done := make(chan struct{})
	go func() {
		for range 100 { // flapping: 200 transitions, queue holds 8
			tr.Record(ComponentStorage, errors.New("x"))
			tr.Record(ComponentStorage, nil)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Record blocked on a stuck notifier")
	}
}

func TestTrackerConcurrent(t *testing.T) {
	n := testutil.NewNotifier("telegram")
	tr := New(3, WithNotifier(n))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = tr.Run(ctx) }()
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			comp := ComponentStorage
			if i%2 == 0 {
				comp = ComponentTelegram
			}
			for j := range 200 {
				if j%5 == 0 {
					tr.Record(comp, nil)
				} else {
					tr.Record(comp, errors.New("fail"))
				}
				tr.Status()
			}
		}()
	}
	wg.Wait()
	// End in a known state.
	tr.Record(ComponentStorage, nil)
	tr.Record(ComponentTelegram, nil)
	if ok, r := tr.Status(); !ok {
		t.Fatalf("status = %v %q", ok, r)
	}
}

// fakeClock is a settable clock safe for concurrent use.
type fakeClock struct{ ns atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.ns.Store(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC).UnixNano())
	return c
}
func (c *fakeClock) now() time.Time      { return time.Unix(0, c.ns.Load()).UTC() }
func (c *fakeClock) add(d time.Duration) { c.ns.Add(int64(d)) }
func texts(ms []domain.AlertMessage) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Text
	}
	return out
}

// Regression (review R2 finding 4): a flapping component used to send a
// ⚠️/✅ pair on every flap (not mutable). Now: at most one failure notice per
// 30 minutes, and a recovery notice only after a failure notice.
func TestTrackerNoticeRateLimit(t *testing.T) {
	n := testutil.NewNotifier("telegram")
	clk := newFakeClock()
	tr := New(1, WithNotifier(n), WithClock(clk.now))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = tr.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	fail := FailingNotice(ComponentStorage, "database is locked")
	ok := RecoveredNotice(ComponentStorage)
	for range 50 { // 50 flaps within a minute
		tr.Record(ComponentStorage, errors.New("database is locked"))
		tr.Record(ComponentStorage, nil)
		clk.add(time.Second)
	}
	waitSends(t, n, 2)
	time.Sleep(20 * time.Millisecond)
	if got := texts(n.Sends()); len(got) != 2 || got[0] != fail || got[1] != ok {
		t.Fatalf("50 flaps: sends = %q", got)
	}

	// Failing again inside the interval: no notice yet; once the interval
	// has passed while it is still failing, the next failure announces it.
	tr.Record(ComponentStorage, errors.New("database is locked"))
	clk.add(29 * time.Minute)
	tr.Record(ComponentStorage, errors.New("database is locked"))
	time.Sleep(20 * time.Millisecond)
	if got := len(n.Sends()); got != 2 {
		t.Fatalf("notice inside the interval: %q", texts(n.Sends()))
	}
	clk.add(time.Minute)
	tr.Record(ComponentStorage, errors.New("database is locked"))
	tr.Record(ComponentStorage, errors.New("database is locked")) // only one
	tr.Record(ComponentStorage, nil)
	waitSends(t, n, 4)
	time.Sleep(20 * time.Millisecond)
	if got := texts(n.Sends()); len(got) != 4 || got[2] != fail || got[3] != ok {
		t.Fatalf("after the interval: sends = %q", got)
	}

	// A failing period without a failure notice recovers silently.
	tr.Record(ComponentStorage, errors.New("database is locked"))
	tr.Record(ComponentStorage, nil)
	time.Sleep(20 * time.Millisecond)
	if got := len(n.Sends()); got != 4 {
		t.Fatalf("silent recovery expected: %q", texts(n.Sends()))
	}
}

// Regression (review R2 finding 3): notices were queued after the lock was
// released, so under concurrent Record a "해소" could be queued before the
// "오류" it resolves. The queue order must be the transition order: notices
// strictly alternate ⚠️/✅, starting with ⚠️, and the last one matches the
// final state.
func TestTrackerNoticeOrderUnderConcurrency(t *testing.T) {
	for round := range 20 {
		tr := New(1, WithNotifier(testutil.NewNotifier("telegram")))
		tr.noticeEvery = 0                    // no rate limit: every transition is announced
		tr.notices = make(chan string, 1<<16) // never drop
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range 300 {
					if (g+j)%2 == 0 {
						tr.Record(ComponentStorage, errors.New("x"))
					} else {
						tr.Record(ComponentStorage, nil)
					}
				}
			}()
		}
		wg.Wait()
		healthy, _ := tr.Status()
		close(tr.notices)
		var got []string
		for s := range tr.notices {
			got = append(got, s)
		}
		fail, ok := FailingNotice(ComponentStorage, "x"), RecoveredNotice(ComponentStorage)
		for i, s := range got {
			want := fail
			if i%2 == 1 {
				want = ok
			}
			if s != want {
				t.Fatalf("round %d: notice %d of %d = %q, want %q", round, i, len(got), s, want)
			}
		}
		if last := len(got) > 0 && got[len(got)-1] == fail; last == healthy {
			t.Fatalf("round %d: last notice failing=%v but healthy=%v", round, last, healthy)
		}
	}
}
