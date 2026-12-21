package bot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

// flakyMe fails its first call, then returns the bot with privacy mode on.
type flakyMe struct{ calls atomic.Int32 }

func (f *flakyMe) GetMe(context.Context) (notify.BotUser, error) {
	if f.calls.Add(1) == 1 {
		return notify.BotUser{}, errors.New("dial tcp: lookup api.telegram.org: no such host")
	}
	return notify.BotUser{ID: 1, Username: "tersewatch_bot", CanReadAllGroupMessages: false}, nil
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

func captureBotLog() (*slog.Logger, func() string) {
	var buf bytes.Buffer
	var mu sync.Mutex
	l := slog.New(slog.NewTextHandler(lockedWriter{&buf, &mu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return l, func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }
}

// B3: a getMe that failed at boot (network not up yet) is retried on a later
// successful poll once its backoff is due, so /cmd@bot starts working
// without a restart. Privacy mode is logged once.
func TestGetMeRetriedLazily(t *testing.T) {
	me := &flakyMe{}
	clk := &testClock{t: now}
	logger, logs := captureBotLog()
	out := testutil.NewNotifier("telegram")
	mute := notify.NewMute(clk.now)
	var polls atomic.Int32
	var callsBeforeDue int32
	up := updaterFunc(func(ctx context.Context, _ int64, _ time.Duration) ([]notify.Update, error) {
		switch polls.Add(1) {
		case 1:
			return nil, nil // reachable again, but the retry is not due yet
		case 2:
			callsBeforeDue = me.calls.Load()
			clk.set(now.Add(identifyRetryFirst + time.Second))
			u := upd(1, "/mute@TerseWatch_Bot 1h")
			u.Date = clk.now()
			return []notify.Update{u}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	b := New(Deps{Updates: up, Me: me, Notifier: out, Mute: mute, AllowedChatIDs: []int64{allowedChat}, Now: clk.now, Logger: logger})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = b.Run(ctx)

	if callsBeforeDue != 1 {
		t.Fatalf("getMe retried before its backoff was due (calls = %d)", callsBeforeDue)
	}
	if n := me.calls.Load(); n != 2 {
		t.Fatalf("getMe calls = %d, want 2 (boot + one lazy retry)", n)
	}
	if len(mute.Active()) == 0 {
		t.Fatal("/mute@bot must work once getMe succeeded on retry")
	}
	l := logs()
	if strings.Count(l, "telegram getMe failed") != 1 || !strings.Contains(l, "retry_in=15s") {
		t.Fatalf("getMe failure must be logged with its retry delay:\n%s", l)
	}
	if strings.Count(l, "privacy mode is on") != 1 || !strings.Contains(l, "level=WARN msg=\"telegram bot privacy mode is on") {
		t.Fatalf("privacy mode must be warned about once:\n%s", l)
	}
	if !strings.Contains(l, "/cmd@tersewatch_bot") {
		t.Fatalf("privacy warning must name the /cmd@bot form:\n%s", l)
	}
}

// Privacy mode off: no warning.
func TestGetMePrivacyOffNoWarning(t *testing.T) {
	logger, logs := captureBotLog()
	b := New(Deps{Me: privacyOffMe{}, Logger: logger})
	b.identify(context.Background())
	if l := logs(); strings.Contains(l, "privacy mode is on") || !strings.Contains(l, "can_read_all_group_messages=true") {
		t.Fatalf("unexpected log:\n%s", l)
	}
}

type privacyOffMe struct{}

func (privacyOffMe) GetMe(context.Context) (notify.BotUser, error) {
	return notify.BotUser{ID: 1, Username: "tw_bot", CanReadAllGroupMessages: true}, nil
}

// B4: commands from a chat that is not allowlisted are warned about once per
// chat (id + hint), never with the message text, and never answered.
func TestUnknownChatWarnedOnce(t *testing.T) {
	logger, logs := captureBotLog()
	out := testutil.NewNotifier("telegram")
	ups := []notify.Update{
		{UpdateID: 1, ChatID: 555, MessageID: 1, Text: "/status secret-555"},
		{UpdateID: 2, ChatID: 555, MessageID: 2, Text: "/resolve 42 secret-555-again"},
		{UpdateID: 3, ChatID: 556, MessageID: 3, Text: "just chatting secret-556"},
		{UpdateID: 4, ChatID: 557, MessageID: 4, Text: "#42 더 자세히 secret-557"},
		{UpdateID: 5, ChatID: 558, MessageID: 5, Text: "/status", FromBot: true},
		{UpdateID: 6, ChatID: allowedChat, MessageID: 6, Text: "/help", UserID: 999}, // allowed chat: no warning
	}
	b := New(Deps{Updates: queueUpdater(ups), Notifier: out, Mute: notify.NewMute(func() time.Time { return now }),
		AllowedChatIDs: []int64{allowedChat}, Now: func() time.Time { return now }, Logger: logger})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = b.Run(ctx)

	l := logs()
	const msg = "ignoring commands from a chat that is not allowlisted"
	if n := strings.Count(l, msg); n != 2 {
		t.Fatalf("want one warning each for chats 555 and 557, got %d:\n%s", n, l)
	}
	for _, want := range []string{"chat_id=555", "chat_id=557", "telegram.allowed_chat_ids", "level=WARN"} {
		if !strings.Contains(l, want) {
			t.Fatalf("log must contain %q:\n%s", want, l)
		}
	}
	if strings.Contains(l, "secret") {
		t.Fatalf("message text must never be logged:\n%s", l)
	}
	for _, s := range out.Sends() {
		if s.ChatID != allowedChat {
			t.Fatalf("replied to a non-allowlisted chat: %+v", s)
		}
	}
}

func TestUnknownChatWarningsCapped(t *testing.T) {
	logger, logs := captureBotLog()
	b := New(Deps{AllowedChatIDs: []int64{allowedChat}, Logger: logger})
	for i := range maxWarnedChats + 10 {
		b.warnUnknownChat(notify.Update{ChatID: int64(1000 + i), Text: "/status"})
	}
	if n := strings.Count(logs(), "not allowlisted"); n != maxWarnedChats {
		t.Fatalf("warnings = %d, want cap %d", n, maxWarnedChats)
	}
}
