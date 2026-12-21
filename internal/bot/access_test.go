package bot

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/notify"
)

type fakeMe struct {
	name  string
	err   error
	calls *atomic.Int32
}

func (f fakeMe) GetMe(ctx context.Context) (notify.BotUser, error) {
	if f.calls != nil {
		f.calls.Add(1)
	}
	if _, ok := ctx.Deadline(); !ok {
		return notify.BotUser{}, errors.New("getMe without a deadline")
	}
	if f.err != nil {
		return notify.BotUser{}, f.err
	}
	return notify.BotUser{ID: 1, Username: f.name}, nil
}

// Linked-channel posts and anonymous/channel senders are ignored in an
// allowed chat, with and without a user allowlist (R4 F4).
func TestChannelOriginIgnored(t *testing.T) {
	cases := []struct {
		name string
		u    notify.Update
	}{
		{"auto-forward from linked channel", notify.Update{UserID: telegramServiceUserID, SenderChat: true, AutoForward: true}},
		{"service account only", notify.Update{UserID: telegramServiceUserID}},
		{"sender_chat only", notify.Update{UserID: allowedUser, SenderChat: true}},
		{"is_automatic_forward only", notify.Update{UserID: allowedUser, AutoForward: true}},
	}
	for _, users := range [][]int64{nil, {allowedUser, telegramServiceUserID}} {
		for _, c := range cases {
			for _, text := range []string{"/mute 7d", "/mute main-db 1h", "/resolve 42 from channel", "/status", "/unmute"} {
				f := newUserFixture(users...)
				f.b.targets = map[string]bool{"main-db": true}
				f.mute.MuteTarget("cache", time.Hour) // /unmute must not clear it
				u := c.u
				u.UpdateID, u.ChatID, u.MessageID, u.Text = 1, allowedChat, 9, text
				f.b.HandleUpdate(context.Background(), u)
				who := c.name + " " + text
				f.assertNoEffect(t, who)
				if m, _ := f.mute.TargetMuted("main-db"); m {
					t.Errorf("%s: target mute applied", who)
				}
				if m, _ := f.mute.TargetMuted("cache"); !m {
					t.Errorf("%s: /unmute applied", who)
				}
			}
		}
	}
}

// A forwarded channel post arriving through the poll loop is dropped too.
func TestRunIgnoresForwardedChannelPost(t *testing.T) {
	f := newUserFixture()
	ups := []notify.Update{{UpdateID: 1, ChatID: allowedChat, MessageID: 5, Text: "/mute 7d", UserID: telegramServiceUserID, SenderChat: true, AutoForward: true}}
	f.b.d.Updates = queueUpdater(ups)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = f.b.Run(ctx)
	f.assertNoEffect(t, "forwarded channel post")
}

func TestCommandsForOtherBotsIgnored(t *testing.T) {
	calls := &atomic.Int32{}
	f := newMuteFixture(nil)
	f.b.d.Me = fakeMe{name: "TerseWatch_Bot", calls: calls}
	f.b.d.Updates = queueUpdater()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_ = f.b.Run(ctx) // Run asks getMe once
	cancel()
	if n := calls.Load(); n != 1 {
		t.Fatalf("getMe calls = %d, want 1", n)
	}
	for _, cmd := range []string{"/mute@OtherBot 1h", "/mute@OtherBot main-db 1h", "/status@OtherBot", "/help@other_bot"} {
		if got := f.send(cmd); got != "" {
			t.Errorf("%q answered %q", cmd, got)
		}
	}
	if len(f.mute.Active()) != 0 {
		t.Fatal("a command for another bot muted TerseWatch")
	}
	if got := f.send("/mute@tersewatch_bot main-db 1h"); !strings.Contains(got, "main-db 알림을 1h") {
		t.Errorf("own name (case-insensitive) => %q", got)
	}
	if got := f.send("/unmute@TERSEWATCH_BOT main-db"); !strings.Contains(got, "main-db 음소거를 해제") {
		t.Errorf("own name => %q", got)
	}
}

// When getMe fails (or is not wired), bare commands still work and any
// /cmd@name is ignored.
func TestGetMeFailureAcceptsOnlyBareCommands(t *testing.T) {
	for name, me := range map[string]SelfGetter{"failing": fakeMe{err: errors.New("boom")}, "nil": nil, "empty username": fakeMe{}} {
		f := newMuteFixture(nil)
		f.b = New(Deps{Notifier: f.out, Mute: f.mute, Targets: []string{"main-db"}, AllowedChatIDs: []int64{allowedChat}, Now: f.clk.now, Me: me})
		f.b.identify(context.Background())
		if got := f.send("/mute@tersewatch_bot 1h"); got != "" {
			t.Errorf("%s: addressed command answered %q", name, got)
		}
		if got := f.send("/mute 1h"); !strings.Contains(got, "1h 동안") {
			t.Errorf("%s: bare command => %q", name, got)
		}
	}
}

// An exact configured target is always a target; spaced durations parse;
// the 7d cap holds (R4 F5, F6).
func TestMuteParsingFX3(t *testing.T) {
	f0 := newMuteFixture(nil)
	f0.b.targets["d1"] = true
	f0.b.targets["m30"] = true
	for _, c := range []struct {
		cmd    string
		target string
		d      time.Duration
	}{
		{"/mute main-db 1시간 30분", "main-db", 90 * time.Minute},
		{"/mute 1시간 30분 main-db", "main-db", 90 * time.Minute},
		{"/mute main-db 1h 30m", "main-db", 90 * time.Minute},
		{"/mute 1시간 30분", "", 90 * time.Minute},
		{"/mute 6일 23시간 59분", "", 7*24*time.Hour - time.Minute},
		{"/mute d1", "d1", defaultMute},
		{"/mute d1 2h", "d1", 2 * time.Hour},
		{"/mute 2h m30", "m30", 2 * time.Hour},
		{"/mute cache", "cache", defaultMute},
	} {
		target, d, err := f0.b.parseMuteArgs(strings.TrimPrefix(c.cmd, "/mute"))
		if err != nil || target != c.target || d != c.d {
			t.Errorf("%q => %q %v %v, want %q %v", c.cmd, target, d, err, c.target, c.d)
		}
	}
	for cmd, want := range map[string]string{
		"/mute main-db 1h 2h":        "사용법: /mute",
		"/mute 30분 1시간":              "사용법: /mute",
		"/mute 1d 1h 1m 1s":          "사용법: /mute",
		"/mute main-db 7일 1분":        "최대 7d",
		"/mute 7d 1h":                "최대 7d",
		"/mute main-db cache":        "사용법: /mute",
		"/mute 1시간 30분 nope":         "알 수 없는 대상입니다: nope",
		"/mute main-db 1시간 30분 more": "사용법: /mute",
	} {
		f := newMuteFixture(nil)
		if got := f.send(cmd); !strings.Contains(got, want) {
			t.Errorf("%q => %q, want %q", cmd, got, want)
		}
		if len(f.mute.Active()) != 0 {
			t.Errorf("%q must not mute anything", cmd)
		}
	}
	f := newMuteFixture(nil)
	if got := f.send("/mute main-db 1시간 30분"); !strings.Contains(got, "main-db 알림을 1h 30m 동안") {
		t.Errorf("reply %q", got)
	}
}

func TestUnmuteWhenNothingMuted(t *testing.T) {
	f := newMuteFixture(nil)
	if got := f.send("/unmute"); got != "음소거 중인 알림이 없습니다." {
		t.Errorf("got %q", got)
	}
	if got := f.send("/unmute main-db"); got != "main-db은(는) 음소거 상태가 아니었습니다." {
		t.Errorf("got %q", got)
	}
	// An expired mute counts as nothing muted.
	f.send("/mute 10m")
	f.clk.add(11 * time.Minute)
	if got := f.send("/unmute"); got != "음소거 중인 알림이 없습니다." {
		t.Errorf("after expiry got %q", got)
	}
}

// Bot commands with a nil Mute stay safe.
func TestNilMuteCommands(t *testing.T) {
	f := newMuteFixture(nil)
	f.b.d.Mute = nil
	for _, cmd := range []string{"/mute 1h", "/unmute", "/unmute main-db"} {
		if got := f.send(cmd); got != "음소거를 사용할 수 없습니다." {
			t.Errorf("%q => %q", cmd, got)
		}
	}
	if got := f.send("/status"); !strings.Contains(got, "TerseWatch 상태") {
		t.Errorf("status => %q", got)
	}
}
