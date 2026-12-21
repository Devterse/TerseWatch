// Package selfhealth tracks failures of TerseWatch's own critical paths
// (Telegram delivery, storage writes) so the external heartbeat can report
// failure and a best-effort notice can be sent when alerts silently stop
// working while the process itself is still alive.
package selfhealth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

// Components recorded by the daemon.
const (
	// ComponentTelegram is alert delivery: sendMessage and editMessageText.
	ComponentTelegram = "telegram"
	// ComponentTelegramToken is the bot's getUpdates polling: it fails only
	// on 401/403/404 (invalid, revoked or blocked token). It is kept apart
	// from ComponentTelegram so a successful poll can never clear failed
	// alert sends (e.g. the bot was kicked from the alert chat).
	ComponentTelegramToken = "telegram_token"
	ComponentStorage       = "storage"
)

const (
	// maxErrRunes bounds the stored last error of one component.
	maxErrRunes = 300
	// noticeQueue bounds pending best-effort notices; more are dropped.
	noticeQueue = 8
	// noticeTimeout bounds one notice send.
	noticeTimeout = 10 * time.Second
	// failNoticeEvery is the minimum interval between two failure notices
	// of one component, so a flapping component cannot flood the chat.
	failNoticeEvery = 30 * time.Minute
)

// Tracker counts consecutive failures per component. It is safe for
// concurrent use. A nil *Tracker is valid: Record does nothing and Status is
// always healthy.
type Tracker struct {
	failAfter int
	redact    func(string) string
	log       *slog.Logger
	notifier  domain.Notifier
	notices   chan string
	now       func() time.Time
	// noticeEvery is failNoticeEvery (a field so tests can change it).
	noticeEvery time.Duration

	mu    sync.Mutex
	comps map[string]*compState
}

type compState struct {
	fails   int
	lastErr string
	failing bool // fails reached failAfter; cleared by the next success
	// notified: a failure notice was queued for the current failing period,
	// so its recovery is announced too.
	notified bool
	// lastFailNotice is when the last failure notice was queued.
	lastFailNotice time.Time
}

// Option configures a Tracker.
type Option func(*Tracker)

// WithLogger sets the logger for transition logs (default: discard).
func WithLogger(l *slog.Logger) Option {
	return func(t *Tracker) {
		if l != nil {
			t.log = l
		}
	}
}

// WithRedact sets a function applied to every recorded error text before it
// is stored, e.g. to remove the bot token. Errors given to Record should
// already be sanitized; this is a second line of defence.
func WithRedact(fn func(string) string) Option {
	return func(t *Tracker) {
		if fn != nil {
			t.redact = fn
		}
	}
}

// WithClock sets the clock used for the notice rate limit (default
// time.Now).
func WithClock(now func() time.Time) Option {
	return func(t *Tracker) {
		if now != nil {
			t.now = now
		}
	}
}

// WithNotifier enables best-effort MsgSelf notices on the healthy→unhealthy
// transition (and back) of every component except the telegram ones. Notices
// are queued and sent by Run, so Record never blocks on them. At most one
// failure notice per component is sent per 30 minutes (a component that
// starts failing again sooner is announced once the interval has passed, if
// it is still failing then), and a recovery is announced only when its
// failure was.
func WithNotifier(n domain.Notifier) Option {
	return func(t *Tracker) { t.notifier = n }
}

// New returns a Tracker that reports unhealthy once a component has
// failAfter consecutive failures. failAfter < 1 is treated as 1.
func New(failAfter int, opts ...Option) *Tracker {
	t := &Tracker{
		failAfter:   max(failAfter, 1),
		redact:      func(s string) string { return s },
		log:         slog.New(slog.DiscardHandler),
		comps:       map[string]*compState{},
		now:         time.Now,
		noticeEvery: failNoticeEvery,
	}
	for _, o := range opts {
		o(t)
	}
	if t.notifier != nil {
		t.notices = make(chan string, noticeQueue)
	}
	return t
}

// Record records the outcome of one operation of component: nil is a
// success and resets the consecutive-failure count. A context.Canceled error
// (shutdown, caller gone) is ignored: it says nothing about the component.
// The error text is redacted (WithRedact) before it is truncated, so a
// secret cut at the length limit cannot escape the redaction. Transitions
// are logged once: Warn when the component starts failing, Info when it
// recovers. Notices are queued while the lock is held, so the queue order
// is the transition order ("해소" never precedes its "오류").
func (t *Tracker) Record(component string, err error) {
	if t == nil || (err != nil && errors.Is(err, context.Canceled)) {
		return
	}
	var msg string
	if err != nil {
		msg = textutil.Truncate(t.redact(err.Error()), maxErrRunes)
	}

	t.mu.Lock()
	st := t.comps[component]
	if st == nil {
		if err == nil {
			t.mu.Unlock()
			return // fast path: never failed
		}
		st = &compState{}
		t.comps[component] = st
	}
	var becameFailing, recovered bool
	fails := 0
	if err == nil {
		recovered = st.failing
		fails = st.fails
		if st.notified {
			t.enqueueLocked(component, RecoveredNotice(component))
		}
		st.fails, st.lastErr, st.failing, st.notified = 0, "", false, false
	} else {
		st.fails++
		st.lastErr = msg
		fails = st.fails
		if !st.failing && st.fails >= t.failAfter {
			st.failing = true
			becameFailing = true
		}
		if st.failing && !st.notified && t.notifies(component) {
			now := t.now()
			if st.lastFailNotice.IsZero() || now.Sub(st.lastFailNotice) >= t.noticeEvery {
				if t.enqueueLocked(component, FailingNotice(component, msg)) {
					st.notified = true
					st.lastFailNotice = now
				}
			}
		}
	}
	t.mu.Unlock()

	switch {
	case becameFailing:
		t.log.Warn("tersewatch self-health: component failing", "component", component, "consecutive_failures", fails, "err", msg)
	case recovered:
		t.log.Info("tersewatch self-health: component recovered", "component", component, "failures", fails)
	}
}

// Status reports whether every component is healthy. When not, reason names
// each failing component with its last error, e.g.
// "storage: database is locked (연속 3회 실패)".
func (t *Tracker) Status() (healthy bool, reason string) {
	if t == nil {
		return true, ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var parts []string
	for name, st := range t.comps {
		if st.failing {
			parts = append(parts, fmt.Sprintf("%s: %s (연속 %d회 실패)", name, st.lastErr, st.fails))
		}
	}
	if len(parts) == 0 {
		return true, ""
	}
	sort.Strings(parts)
	return false, strings.Join(parts, "; ")
}

// FailingNotice is the MsgSelf text sent when component starts failing.
func FailingNotice(component, reason string) string {
	s := "⚠️ TerseWatch 자체 오류: " + component + " — " + reason
	if component == ComponentStorage {
		s += " (알림 기록이 저장되지 않고 있습니다)"
	}
	return s
}

// RecoveredNotice is the MsgSelf text sent when component recovers.
func RecoveredNotice(component string) string {
	return "✅ TerseWatch 자체 오류 해소: " + component
}

// notifies reports whether component's transitions are announced. A
// telegram failure is never announced over Telegram (it cannot be
// delivered); the heartbeat reports it.
func (t *Tracker) notifies(component string) bool {
	return t.notices != nil && component != ComponentTelegram && component != ComponentTelegramToken
}

// enqueueLocked queues a notice without blocking (t.mu held) and reports
// whether it was queued.
func (t *Tracker) enqueueLocked(component, text string) bool {
	if !t.notifies(component) {
		return false
	}
	select {
	case t.notices <- text:
		return true
	default:
		t.log.Warn("tersewatch self-health: notice queue full, dropped", "component", component)
		return false
	}
}

// Run sends queued notices until ctx is done. Without a notifier it returns
// at once. Send errors are logged (and recorded by the notifier's own hook).
func (t *Tracker) Run(ctx context.Context) error {
	if t == nil || t.notices == nil {
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case text := <-t.notices:
			sctx, cancel := context.WithTimeout(ctx, noticeTimeout)
			if err := t.notifier.Send(sctx, domain.AlertMessage{Kind: domain.MsgSelf, Text: text}); err != nil && ctx.Err() == nil {
				t.log.Warn("tersewatch self-health: send notice", "err", err)
			}
			cancel()
		}
	}
}
