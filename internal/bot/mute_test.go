package bot

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

type muteClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *muteClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *muteClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var kst = time.FixedZone("KST", 9*3600)

type muteFixture struct {
	clk  *muteClock
	mute *notify.Mute
	out  *testutil.Notifier
	b    *Bot
}

// newMuteFixture: now is 2026-12-19 10:00 UTC = 19:00 KST.
func newMuteFixture(loc *time.Location) *muteFixture {
	f := &muteFixture{clk: &muteClock{t: now}, out: testutil.NewNotifier("telegram")}
	f.mute = notify.NewMute(f.clk.now)
	f.b = New(Deps{
		Notifier:       f.out,
		Mute:           f.mute,
		Targets:        []string{"main-db", "cache", "terselog", "결제-api"},
		Location:       loc,
		AllowedChatIDs: []int64{allowedChat},
		Now:            f.clk.now,
		Status:         func(context.Context) (Status, error) { return Status{}, nil },
		Me:             fakeMe{name: "tersewatch_bot"},
	})
	f.b.identify(context.Background())
	return f
}

func (f *muteFixture) send(text string) string {
	before := len(f.out.Sends())
	f.b.HandleUpdate(context.Background(), notify.Update{UpdateID: 1, ChatID: allowedChat, MessageID: 9, Text: text})
	msgs := f.out.Sends()
	if len(msgs) == before {
		return ""
	}
	return msgs[len(msgs)-1].Text
}

func TestMuteArgParsing(t *testing.T) {
	for _, c := range []struct {
		cmd    string
		target string // "" = global
		d      time.Duration
		reply  string
	}{
		{"/mute main-db 1h", "main-db", time.Hour, "🔕 main-db 알림을 1h 동안 음소거합니다 (~12-19 20:00).\nroot cause가 main-db인 인시던트와 main-db 조기 경보만 보류됩니다. 해제: /unmute main-db"},
		{"/mute    main-db     2h  ", "main-db", 2 * time.Hour, "(~12-19 21:00)"},
		{"/mute main-db\u30001시간", "main-db", time.Hour, "1h 동안"},
		{"/mute 1h30분 cache", "cache", 90 * time.Minute, "cache 알림을 1h 30m 동안"},
		{"/mute terselog", "terselog", 30 * time.Minute, "terselog 알림을 30m 동안"},
		{"/mute 결제-api 1d", "결제-api", 24 * time.Hour, "결제-api 알림을"},
		{"/mute 30분", "", 30 * time.Minute, "🔕 30m 동안 알림을 음소거합니다 (~12-19 19:30). 해제: /unmute"},
		{"/mute@tersewatch_bot 2시간", "", 2 * time.Hour, "2h 동안"},
	} {
		t.Run(c.cmd, func(t *testing.T) {
			f := newMuteFixture(kst)
			got := f.send(c.cmd)
			if !strings.Contains(got, c.reply) {
				t.Errorf("reply %q, want it to contain %q", got, c.reply)
			}
			var muted bool
			var until time.Time
			if c.target == "" {
				muted, until = f.mute.Muted()
			} else {
				muted, until = f.mute.TargetMuted(c.target)
				if g, _ := f.mute.Muted(); g {
					t.Error("a target mute must not mute globally")
				}
			}
			if !muted || !until.Equal(now.Add(c.d)) {
				t.Errorf("muted=%v until=%v, want %v", muted, until, now.Add(c.d))
			}
		})
	}
}

func TestMuteArgErrors(t *testing.T) {
	const list = "대상: cache, main-db, terselog, 결제-api"
	for cmd, want := range map[string]string{
		"/mute 3x":           "사용법: /mute",
		"/mute main-db 1x":   "사용법: /mute",
		"/mute main-db 0m":   "사용법: /mute",
		"/mute main-db -5m":  "사용법: /mute",
		"/mute main-db 1h a": "사용법: /mute",
		"/mute 1h 2h":        "사용법: /mute",
		"/mute 30분입니다":       "사용법: /mute",
		"/mute nope 1h":      "알 수 없는 대상입니다: nope\n" + list,
		"/mute 메인디비":         "알 수 없는 대상입니다: 메인디비\n" + list,
		"/mute Main-DB 1h":   "알 수 없는 대상입니다: Main-DB",
		"/mute main-db 8d":   "최대 7d",
		"/unmute a b":        "사용법: /unmute",
		"/unmute nope":       "알 수 없는 대상입니다: nope\n" + list,
	} {
		f := newMuteFixture(nil)
		if got := f.send(cmd); !strings.Contains(got, want) {
			t.Errorf("%q => %q, want %q", cmd, got, want)
		}
		if len(f.mute.Active()) != 0 {
			t.Errorf("%q must not mute anything", cmd)
		}
	}
}

func TestUnknownTargetWithoutConfiguredTargets(t *testing.T) {
	f := newMuteFixture(nil)
	f.b = New(Deps{Notifier: f.out, Mute: f.mute, AllowedChatIDs: []int64{allowedChat}, Now: f.clk.now})
	if got := f.send("/mute main-db 1h"); !strings.Contains(got, "설정된 대상이 없습니다") {
		t.Errorf("got %q", got)
	}
}

func TestUnmuteForms(t *testing.T) {
	f := newMuteFixture(nil)
	f.send("/mute 1h")
	f.send("/mute main-db 2h")
	f.send("/mute cache 3h")

	got := f.send("/unmute main-db")
	if want := "🔔 main-db 음소거를 해제했습니다.\n전체 음소거는 계속됩니다 (~12-19 11:00). 해제: /unmute"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if m, _ := f.mute.TargetMuted("main-db"); m {
		t.Error("main-db must be unmuted")
	}
	if m, _ := f.mute.TargetMuted("cache"); !m {
		t.Error("cache must stay muted")
	}
	if got := f.send("/unmute  main-db "); !strings.HasPrefix(got, "main-db은(는) 음소거 상태가 아니었습니다.") {
		t.Errorf("got %q", got)
	}
	if got := f.send("/unmute"); got != "🔔 알림 음소거를 해제했습니다 (대상별 음소거 1건 포함)." {
		t.Errorf("got %q", got)
	}
	if len(f.mute.Active()) != 0 {
		t.Fatal("/unmute must clear every mute")
	}
	if got := f.send("/unmute"); got != "음소거 중인 알림이 없습니다." {
		t.Errorf("nothing muted: got %q", got)
	}
	f.send("/mute 1h")
	if got := f.send("/unmute"); got != "🔔 알림 음소거를 해제했습니다." {
		t.Errorf("got %q", got)
	}
	f.send("/mute cache 1h")
	if got := f.send("/unmute cache"); got != "🔔 cache 음소거를 해제했습니다." {
		t.Errorf("without a global mute no extra line: %q", got)
	}
}

func TestStatusShowsMutes(t *testing.T) {
	f := newMuteFixture(kst)
	f.send("/mute main-db 1h")  // 20:00 KST
	f.send("/mute 30m")         // 19:30 KST
	f.send("/mute cache 7d")    // 12-26 19:00 KST
	f.send("/mute terselog 5m") // 19:05 KST
	got := f.send("/status")
	want := "📊 TerseWatch 상태\n🔕 전체 음소거 ~19:30\n🔕 cache ~12-26 19:00\n🔕 main-db ~20:00\n🔕 terselog ~19:05\n"
	if !strings.HasPrefix(got, want) {
		t.Errorf("status:\n%s\nwant prefix:\n%s", got, want)
	}

	// Expired mutes disappear (and are pruned) without any command.
	f.clk.add(45 * time.Minute)
	got = f.send("/status")
	if strings.Contains(got, "전체 음소거") || strings.Contains(got, "terselog ~") || !strings.Contains(got, "🔕 main-db ~20:00") {
		t.Errorf("after expiry:\n%s", got)
	}
	if n := len(f.mute.Active()); n != 2 {
		t.Errorf("active mutes = %d, want 2", n)
	}
}

func TestStatusWithoutLocationUsesClockZone(t *testing.T) {
	f := newMuteFixture(nil)
	f.send("/mute main-db 1h")
	if got := f.send("/status"); !strings.Contains(got, "🔕 main-db ~11:00") {
		t.Errorf("status: %s", got)
	}
}

func TestHelpListsMuteForms(t *testing.T) {
	f := newMuteFixture(nil)
	got := f.send("/help")
	for _, want := range []string{"/mute 30m", "/mute main-db 1h", "/unmute —", "/unmute main-db"} {
		if !strings.Contains(got, want) {
			t.Errorf("help lacks %q:\n%s", want, got)
		}
	}
}

func TestTargetNames(t *testing.T) {
	got := TargetNames([]config.Target{{Name: "main-db"}, {Name: "cache"}})
	if len(got) != 2 || got[0] != "main-db" || got[1] != "cache" {
		t.Errorf("TargetNames = %v", got)
	}
}
