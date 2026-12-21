package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/storage"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

var now = time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

const allowedChat = int64(-100)

var (
	_ Store = (*fakeStore)(nil)
	_ Store = (*storage.SQLite)(nil) // the real store satisfies the narrow interface
)

type fakeStore struct {
	mu          sync.Mutex
	incidents   map[int64]domain.Incident
	resolutions []domain.Resolution
	saveErr     error
	getErr      error
}

func (s *fakeStore) GetIncident(_ context.Context, id int64) (domain.Incident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getErr != nil {
		return domain.Incident{}, s.getErr
	}
	inc, ok := s.incidents[id]
	if !ok {
		return domain.Incident{}, domain.ErrNotFound
	}
	return inc, nil
}

func (s *fakeStore) SaveResolution(_ context.Context, r domain.Resolution) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	s.resolutions = append(s.resolutions, r)
	return nil
}

func (s *fakeStore) savedResolutions() []domain.Resolution {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Resolution(nil), s.resolutions...)
}

type fakeReanalyzer struct {
	a   domain.Analysis
	ic  domain.IncidentContext
	err error
}

func (f fakeReanalyzer) Reanalyze(_ context.Context, id int64) (domain.Analysis, domain.IncidentContext, error) {
	if id != 42 {
		return domain.Analysis{}, domain.IncidentContext{}, fmt.Errorf("load: %w", domain.ErrNotFound)
	}
	return f.a, f.ic, f.err
}

func sampleIC() domain.IncidentContext {
	return domain.IncidentContext{
		CreatedAt: now,
		Incident:  domain.Incident{ID: 42, RootCause: "main-db", Impacted: []string{"terselog"}},
		Evidence:  []domain.EvidenceItem{{ID: "E1", Kind: domain.EvidenceRule, Summary: "main-db 응답 없음"}},
	}
}

type fixture struct {
	b     *Bot
	store *fakeStore
	out   *testutil.Notifier
	mute  *notify.Mute
}

func newFixture(r Reanalyzer) *fixture {
	f := &fixture{
		store: &fakeStore{incidents: map[int64]domain.Incident{42: {ID: 42}}},
		out:   testutil.NewNotifier("telegram"),
		mute:  notify.NewMute(func() time.Time { return now }),
	}
	f.b = New(Deps{
		Notifier:       f.out,
		Store:          f.store,
		Reanalyzer:     r,
		Mute:           f.mute,
		Targets:        []string{"main-db", "cache", "terselog"},
		AllowedChatIDs: []int64{allowedChat},
		Now:            func() time.Time { return now },
		Status: func(context.Context) (Status, error) {
			up, down := true, false
			return Status{
				Active:  []domain.AlertEvent{{Rule: "target_down", Target: "terselog", Metric: domain.MetricUp, Signal: "down"}},
				Open:    []domain.Incident{{ID: 42, RootCause: "main-db", StartedAt: now.Add(-5 * time.Minute)}},
				Targets: []TargetStatus{{Name: "main-db", Up: &down}, {Name: "cache", Up: &up, LastSeen: now.Add(-10 * time.Second), Metrics: []domain.Metric{{Name: "redis.memory_used_percent", Value: 40, Unit: "%"}}}},
			}, nil
		},
	})
	return f
}

func (f *fixture) send(text string) string {
	before := len(f.out.Sends())
	f.b.HandleUpdate(context.Background(), notify.Update{UpdateID: 1, ChatID: allowedChat, MessageID: 9, Text: text})
	msgs := f.out.Sends()
	if len(msgs) == before {
		return ""
	}
	return msgs[len(msgs)-1].Text
}

func TestStatus(t *testing.T) {
	f := newFixture(nil)
	got := f.send("/status")
	for _, want := range []string{"진행 중 인시던트 1건", "#42 root cause: main-db (5m째)", "terselog 응답 없음", "❌ main-db", "✅ cache · 방금 · redis.memory_used_percent 40%"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	m := f.out.Sends()[0]
	if m.Kind != domain.MsgReply || m.ChatID != allowedChat || m.ReplyTo != 9 {
		t.Errorf("reply addressing = %+v", m)
	}
	f.b.d.Me = fakeMe{name: "TerseWatchBot"}
	f.b.identify(context.Background())
	if !strings.Contains(f.send("/status@tersewatchbot"), "TerseWatch 상태") {
		t.Error("own @botname suffix (any case) must be accepted")
	}
}

func TestIncidentCommand(t *testing.T) {
	ok := fakeReanalyzer{a: domain.Analysis{Structured: true, Cause: "풀 고갈", Confidence: domain.ConfidenceMedium, Citations: []domain.Citation{{EvidenceID: "E1", Claim: "down"}}}, ic: sampleIC()}
	f := newFixture(ok)
	for _, cmd := range []string{"/incident 42", "#42 더 자세히", "/incident #42"} {
		got := f.send(cmd)
		if !strings.Contains(got, "root cause: main-db") || !strings.Contains(got, "원인: 풀 고갈") || !strings.Contains(got, "확신도: 중간") {
			t.Errorf("%s:\n%s", cmd, got)
		}
	}
	if got := f.send("/incident 7"); !strings.Contains(got, "#7을(를) 찾을 수 없습니다") {
		t.Errorf("not found: %s", got)
	}
	if got := f.send("/incident abc"); !strings.Contains(got, "사용법") {
		t.Errorf("usage: %s", got)
	}

	disabled := newFixture(fakeReanalyzer{a: domain.Analysis{Disabled: true}, ic: sampleIC()})
	got := disabled.send("/incident 42")
	if !strings.Contains(got, "AI 분석이 비활성화") || !strings.Contains(got, "E1 [rule] main-db 응답 없음") {
		t.Errorf("disabled:\n%s", got)
	}

	failing := newFixture(fakeReanalyzer{err: errors.New("api down"), ic: sampleIC()})
	got = failing.send("/incident 42")
	if !strings.Contains(got, "AI 분석 실패") || !strings.Contains(got, "저장된 증거 1건") || strings.Contains(got, "api down") {
		t.Errorf("failing:\n%s", got)
	}
}

func TestResolve(t *testing.T) {
	f := newFixture(nil)
	got := f.send("/resolve 42 커넥션 풀 20→40")
	if !strings.Contains(got, "#42 해결 메모를 저장") {
		t.Fatalf("got %s", got)
	}
	rs := f.store.savedResolutions()
	if len(rs) != 1 || rs[0].Note != "커넥션 풀 20→40" || rs[0].ChatID != allowedChat || !rs[0].At.Equal(now) || rs[0].IncidentID != 42 {
		t.Fatalf("resolution = %+v", rs)
	}
	for cmd, want := range map[string]string{
		"/resolve 42":     "사용법",
		"/resolve 42    ": "사용법",
		"/resolve x note": "사용법",
		"/resolve 9 note": "#9을(를) 찾을 수 없습니다",
		"/resolve 42 " + strings.Repeat("가", 501): "메모가 너무 깁니다",
	} {
		if got := f.send(cmd); !strings.Contains(got, want) {
			t.Errorf("%q => %s", cmd, got)
		}
	}
	if len(f.store.savedResolutions()) != 1 {
		t.Error("invalid commands must not save")
	}
	f.store.saveErr = errors.New("db locked")
	if got := f.send("/resolve 42 again"); !strings.Contains(got, "저장에 실패") {
		t.Errorf("save failure: %s", got)
	}
}

func TestMuteCommands(t *testing.T) {
	f := newFixture(nil)
	if got := f.send("/mute 2h"); !strings.Contains(got, "2h 동안") {
		t.Fatalf("got %s", got)
	}
	if muted, until := f.mute.Muted(); !muted || !until.Equal(now.Add(2*time.Hour)) {
		t.Fatal("mute not applied")
	}
	if got := f.send("/status"); !strings.Contains(got, "🔕 전체 음소거 ~") {
		t.Error("status must show mute")
	}
	f.send("/unmute")
	if muted, _ := f.mute.Muted(); muted {
		t.Fatal("unmute failed")
	}
	f.send("/mute")
	if _, until := f.mute.Muted(); !until.Equal(now.Add(30 * time.Minute)) {
		t.Error("default mute is 30m")
	}
	if got := f.send("/mute banana"); !strings.Contains(got, "알 수 없는 대상입니다: banana") {
		t.Errorf("got %s", got)
	}
	if got := f.send("/mute 30d"); !strings.Contains(got, "최대") {
		t.Errorf("got %s", got)
	}
}

func TestHelpUnknownAndChatter(t *testing.T) {
	f := newFixture(nil)
	if !strings.Contains(f.send("/help"), "/resolve 42") {
		t.Error("help")
	}
	if !strings.Contains(f.send("/foo"), "알 수 없는 명령") {
		t.Error("unknown")
	}
	if f.send("그냥 대화") != "" {
		t.Error("plain chat text must not be answered")
	}
}

func TestNonAllowlistedIgnored(t *testing.T) {
	f := newFixture(nil)
	f.b.HandleUpdate(context.Background(), notify.Update{ChatID: 999, Text: "/resolve 42 hacked"})
	f.b.HandleUpdate(context.Background(), notify.Update{ChatID: 999, Text: "/mute 1h"})
	if len(f.out.Sends()) != 0 || len(f.store.savedResolutions()) != 0 {
		t.Fatal("non-allowlisted chat must be silently ignored")
	}
	if muted, _ := f.mute.Muted(); muted {
		t.Fatal("non-allowlisted /mute applied")
	}
}

// TestRunWithFakeTelegram drives Run against an httptest Telegram server
// through the real notify.Telegram client.
func TestRunWithFakeTelegram(t *testing.T) {
	const token = "999:BOT-TOKEN-xyz"
	srv := testutil.NewTelegramServer(t, token, testutil.WithFirstMessageID(77))
	srv.QueueUpdates(fmt.Sprintf(`[
		{"update_id":9,"message":{"message_id":3,"date":%d,"text":"/mute 1h","chat":{"id":-100}}},
		{"update_id":10,"message":{"message_id":1,"text":"/resolve 42 secret-note-from-stranger","chat":{"id":555}}},
		{"update_id":11,"message":{"message_id":2,"date":%d,"text":"/resolve 42 풀 확대","chat":{"id":-100}}}]`,
		now.Add(-10*time.Minute).Unix(), now.Unix()))

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(lockedWriter{&logBuf, &logMu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tg := notify.NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{-100}}, token, srv.Client(), logger)
	store := &fakeStore{incidents: map[int64]domain.Incident{42: {ID: 42}}}
	mute := notify.NewMute(func() time.Time { return now })
	b := New(Deps{Updates: tg, Notifier: tg, Store: store, Mute: mute, AllowedChatIDs: ChatIDsFrom(config.TelegramConfig{ChatIDs: []int64{-100}}), PollTimeout: 0, Logger: logger, Now: func() time.Time { return now }})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		n, p := len(srv.CallsTo("sendMessage")), len(srv.CallsTo("getUpdates"))
		if n >= 1 && p >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout: sent=%d polls=%d", n, p)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	sent := srv.CallsTo("sendMessage")
	if len(sent) != 1 || sent[0].ChatID() != -100 {
		t.Fatalf("replies = %+v (stranger must get nothing)", sent)
	}
	polls := srv.CallsTo("getUpdates")
	if polls[0].Offset() != 0 || polls[1].Offset() != 12 {
		t.Errorf("offsets = %d, %d, want [0 12 ...]", polls[0].Offset(), polls[1].Offset())
	}
	if muted, _ := mute.Muted(); muted {
		t.Error("stale /mute queued before start must be skipped")
	}
	rs := store.savedResolutions()
	if len(rs) != 1 || rs[0].Note != "풀 확대" {
		t.Fatalf("resolutions = %+v", rs)
	}
	logMu.Lock()
	defer logMu.Unlock()
	if strings.Contains(logBuf.String(), "secret-note-from-stranger") || strings.Contains(logBuf.String(), token) {
		t.Fatalf("log leaks message text or token:\n%s", logBuf.String())
	}
}

type lockedWriter struct {
	b  *bytes.Buffer
	mu *sync.Mutex
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func TestRunBacksOffOnError(t *testing.T) {
	var calls int
	var mu sync.Mutex
	up := updaterFunc(func(ctx context.Context, _ int64, _ time.Duration) ([]notify.Update, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return nil, errors.New("network down")
	})
	b := New(Deps{Updates: up, Notifier: testutil.NewNotifier("telegram")})
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_ = b.Run(ctx)
	mu.Lock()
	defer mu.Unlock()
	if calls < 1 || calls > 2 {
		t.Errorf("calls = %d, want backoff (1s then 2s)", calls)
	}
}

type updaterFunc func(ctx context.Context, offset int64, timeout time.Duration) ([]notify.Update, error)

func (f updaterFunc) GetUpdates(ctx context.Context, offset int64, timeout time.Duration) ([]notify.Update, error) {
	return f(ctx, offset, timeout)
}

// Regression (verify C defect 3): the note may start on the next line.
func TestResolveMultilineNote(t *testing.T) {
	f := newFixture(nil)
	for _, cmd := range []string{"/resolve 42\n커넥션 풀 20→40\n인덱스 추가", "/resolve\t42 \n 커넥션 풀 20→40\n인덱스 추가  "} {
		if got := f.send(cmd); !strings.Contains(got, "#42 해결 메모를 저장") {
			t.Fatalf("%q => %s", cmd, got)
		}
	}
	rs := f.store.savedResolutions()
	if len(rs) != 2 {
		t.Fatalf("resolutions = %+v", rs)
	}
	for _, r := range rs {
		if r.IncidentID != 42 || r.Note != "커넥션 풀 20→40\n인덱스 추가" {
			t.Errorf("note = %q (id %d), want internal newline kept", r.Note, r.IncidentID)
		}
	}
	if got := f.send("/resolve 42\n\n"); !strings.Contains(got, "사용법") {
		t.Errorf("empty multi-line note => %s", got)
	}
	if got := f.send("/incident\n42"); got == "" || strings.Contains(got, "사용법") {
		t.Errorf("/incident with newline => %s", got)
	}
}

// loadFailReanalyzer always fails to load the stored context.
type loadFailReanalyzer struct{ err error }

func (r loadFailReanalyzer) Reanalyze(context.Context, int64) (domain.Analysis, domain.IncidentContext, error) {
	return domain.Analysis{}, domain.IncidentContext{}, fmt.Errorf("load context: %w", r.err)
}

// Regression (verify C defect 4): a missing/unloadable context must not be
// reported as a missing incident.
func TestIncidentWithoutStoredEvidence(t *testing.T) {
	for name, loadErr := range map[string]error{
		"context not found":  domain.ErrNotFound,
		"context load error": errors.New("disk I/O error"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(loadFailReanalyzer{err: loadErr})
			f.store.incidents[42] = domain.Incident{ID: 42, RootCause: "main-db", Impacted: []string{"terselog"}, Status: domain.IncidentResolved, Summary: "main-db down"}
			got := f.send("/incident 42")
			if strings.Contains(got, "찾을 수 없습니다") || !strings.Contains(got, "root cause: main-db") || !strings.Contains(got, "저장된 증거 없음") {
				t.Errorf("existing incident without context:\n%s", got)
			}
			if got := f.send("/incident 7"); !strings.Contains(got, "#7을(를) 찾을 수 없습니다") {
				t.Errorf("missing incident => %s", got)
			}
		})
	}
	f := newFixture(loadFailReanalyzer{err: domain.ErrNotFound})
	f.store.getErr = errors.New("db locked")
	if got := f.send("/incident 42"); !strings.Contains(got, "조회에 실패") || strings.Contains(got, "찾을 수 없습니다") || strings.Contains(got, "db locked") {
		t.Errorf("store failure => %s", got)
	}
}

// hangingReanalyzer blocks every Reanalyze until release is closed.
type hangingReanalyzer struct {
	started chan int64
	release chan struct{}
}

func (h hangingReanalyzer) Reanalyze(ctx context.Context, id int64) (domain.Analysis, domain.IncidentContext, error) {
	h.started <- id
	select {
	case <-h.release:
	case <-ctx.Done():
	}
	return domain.Analysis{Disabled: true}, sampleIC(), nil
}

// queueUpdater returns the given batches one per call, then blocks.
func queueUpdater(batches ...[]notify.Update) updaterFunc {
	var mu sync.Mutex
	return func(ctx context.Context, _ int64, _ time.Duration) ([]notify.Update, error) {
		mu.Lock()
		if len(batches) > 0 {
			b := batches[0]
			batches = batches[1:]
			mu.Unlock()
			return b, nil
		}
		mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
}

func upd(id int64, text string) notify.Update {
	return notify.Update{UpdateID: id, ChatID: allowedChat, MessageID: 100 + id, Text: text}
}

// Two hung /incident analyses fill the AI slots; /mute must still apply at
// once, and a third /incident (whichever loses the race for a slot) is told
// it is queued instead of blocking the poll loop.
func TestQuickCommandsNeverWaitBehindAnalyses(t *testing.T) {
	h := hangingReanalyzer{started: make(chan int64, 8), release: make(chan struct{})}
	out := testutil.NewNotifier("telegram")
	mute := notify.NewMute(func() time.Time { return now })
	b := New(Deps{
		Updates: queueUpdater(
			[]notify.Update{upd(1, "/incident 42"), upd(2, "#42 더 자세히")},
			[]notify.Update{upd(3, "/incident 42"), upd(4, "/mute 10m")},
		),
		Notifier:       out,
		Reanalyzer:     h,
		Mute:           mute,
		AllowedChatIDs: []int64{allowedChat},
		Now:            func() time.Time { return now },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()

	for range 2 {
		select {
		case <-h.started:
		case <-time.After(2 * time.Second):
			t.Fatal("analyses did not start")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if muted, _ := mute.Muted(); muted && countReplies(out, analysisQueuedText) == 1 && hasReply(out, 104, "10m 동안") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mute not applied / no queued reply while analyses hang: %+v", out.Sends())
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case id := <-h.started:
		t.Fatalf("third analysis %d started while both slots are busy", id)
	default:
	}

	// Releasing the hung analyses lets the queued one run.
	close(h.release)
	select {
	case <-h.started:
	case <-time.After(2 * time.Second):
		t.Fatal("queued analysis never ran")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAnalysisQueueBounded(t *testing.T) {
	h := hangingReanalyzer{started: make(chan int64, 16), release: make(chan struct{})}
	defer close(h.release)
	out := testutil.NewNotifier("telegram")
	b := New(Deps{Notifier: out, Reanalyzer: h, AllowedChatIDs: []int64{allowedChat}, Now: func() time.Time { return now }})
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); b.wg.Wait() }()
	total := maxConcurrentCommands + maxQueuedAnalyses + 1
	for i := range total {
		b.dispatch(ctx, upd(int64(i+1), "/incident 42"))
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		var queued, busy int
		for _, m := range out.Sends() {
			switch m.Text {
			case analysisQueuedText:
				queued++
			case analysisBusyText:
				busy++
			}
		}
		if queued == maxQueuedAnalyses && busy == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued=%d busy=%d, want %d and 1", queued, busy, maxQueuedAnalyses)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestIsAnalysisCommand(t *testing.T) {
	for text, want := range map[string]bool{
		"/incident 42": true, "/INCIDENT@tw_bot 42": true, "#42 더 자세히": true, " #7": true,
		"/mute 30m": false, "/unmute": false, "/status": false, "/resolve 42 x": false, "/help": false, "hello #42": false,
		"/incident@OtherBot 42": false,
	} {
		b := New(Deps{Me: fakeMe{name: "tw_bot"}})
		b.identify(context.Background())
		if got := b.isAnalysisCommand(text); got != want {
			t.Errorf("isAnalysisCommand(%q) = %v, want %v", text, got, want)
		}
	}
}

func hasReply(out *testutil.Notifier, replyTo int64, contains string) bool {
	for _, m := range out.Sends() {
		if m.ReplyTo == replyTo && strings.Contains(m.Text, contains) {
			return true
		}
	}
	return false
}

func countReplies(out *testutil.Notifier, text string) int {
	n := 0
	for _, m := range out.Sends() {
		if m.Text == text {
			n++
		}
	}
	return n
}

const (
	allowedUser = int64(4242)
	strangerID  = int64(5151)
)

// newUserFixture is newFixture with a per-user allowlist.
func newUserFixture(users ...int64) *fixture {
	f := &fixture{
		store: &fakeStore{incidents: map[int64]domain.Incident{42: {ID: 42}}},
		out:   testutil.NewNotifier("telegram"),
		mute:  notify.NewMute(func() time.Time { return now }),
	}
	f.b = New(Deps{
		Notifier:       f.out,
		Store:          f.store,
		Mute:           f.mute,
		AllowedChatIDs: []int64{allowedChat},
		AllowedUserIDs: users,
		Now:            func() time.Time { return now },
		Status:         func(context.Context) (Status, error) { return Status{}, nil },
	})
	return f
}

func (f *fixture) sendAs(user int64, fromBot bool, text string) {
	f.b.HandleUpdate(context.Background(), notify.Update{UpdateID: 1, ChatID: allowedChat, MessageID: 9, UserID: user, FromBot: fromBot, Text: text})
}

func (f *fixture) assertNoEffect(t *testing.T, who string) {
	t.Helper()
	if n := len(f.out.Sends()); n != 0 {
		t.Errorf("%s: got %d replies, want none", who, n)
	}
	if rs := f.store.savedResolutions(); len(rs) != 0 {
		t.Errorf("%s: resolution saved: %+v", who, rs)
	}
	if muted, _ := f.mute.Muted(); muted {
		t.Errorf("%s: /mute applied", who)
	}
}

func TestAllowedUsersUnknownUserIgnored(t *testing.T) {
	f := newUserFixture(allowedUser)
	for _, cmd := range []string{"/status", "/resolve 42 hacked", "/mute 1h", "/help", "#42 더 자세히"} {
		f.sendAs(strangerID, false, cmd)
	}
	f.assertNoEffect(t, "unknown user in allowed chat")
}

func TestAllowedUsersMissingFromIgnored(t *testing.T) {
	f := newUserFixture(allowedUser)
	for _, cmd := range []string{"/status", "/resolve 42 hacked", "/mute 1h"} {
		f.sendAs(0, false, cmd)
	}
	f.assertNoEffect(t, "message without from")
}

func TestAllowedUserWorks(t *testing.T) {
	f := newUserFixture(allowedUser, 1)
	f.sendAs(allowedUser, false, "/resolve 42 풀 확대")
	if rs := f.store.savedResolutions(); len(rs) != 1 || rs[0].Note != "풀 확대" {
		t.Fatalf("resolutions = %+v", rs)
	}
	f.sendAs(allowedUser, false, "/mute 1h")
	if muted, _ := f.mute.Muted(); !muted {
		t.Fatal("allowed user /mute not applied")
	}
	if n := len(f.out.Sends()); n != 2 {
		t.Fatalf("replies = %d, want 2", n)
	}
}

func TestEmptyUserListKeepsChatOnlyBehaviour(t *testing.T) {
	f := newUserFixture()
	f.sendAs(strangerID, false, "/resolve 42 any member")
	f.sendAs(0, false, "/mute 1h")
	if rs := f.store.savedResolutions(); len(rs) != 1 {
		t.Fatalf("resolutions = %+v", rs)
	}
	if muted, _ := f.mute.Muted(); !muted {
		t.Fatal("/mute without from must work when no user list is set")
	}
}

func TestBotSenderAlwaysIgnored(t *testing.T) {
	for _, users := range [][]int64{nil, {allowedUser}} {
		f := newUserFixture(users...)
		f.sendAs(allowedUser, true, "/resolve 42 from a bot")
		f.sendAs(allowedUser, true, "/mute 1h")
		f.sendAs(allowedUser, true, "/status")
		f.assertNoEffect(t, fmt.Sprintf("bot sender (users=%v)", users))
	}
}

// TestRunIgnoresUnknownUser drives the poll loop (dispatch path) with a user
// allowlist: the stranger's text is neither answered nor logged.
func TestRunIgnoresUnknownUser(t *testing.T) {
	const token = "999:BOT-TOKEN-xyz"
	srv := testutil.NewTelegramServer(t, token, testutil.WithFirstMessageID(77))
	srv.QueueUpdates(fmt.Sprintf(`[
		{"update_id":1,"message":{"message_id":1,"date":%d,"text":"/resolve 42 secret-from-stranger","chat":{"id":-100},"from":{"id":5151,"is_bot":false}}},
		{"update_id":2,"message":{"message_id":2,"date":%d,"text":"/resolve 42 secret-from-bot","chat":{"id":-100},"from":{"id":4242,"is_bot":true}}},
		{"update_id":3,"message":{"message_id":3,"date":%d,"text":"/resolve 42 풀 확대","chat":{"id":-100},"from":{"id":4242,"is_bot":false}}}]`,
		now.Unix(), now.Unix(), now.Unix()))

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(lockedWriter{&logBuf, &logMu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{-100}, AllowedUserIDs: []int64{allowedUser}}
	tg := notify.NewTelegram(cfg, token, srv.Client(), logger)
	store := &fakeStore{incidents: map[int64]domain.Incident{42: {ID: 42}}}
	b := New(Deps{Updates: tg, Notifier: tg, Store: store, Mute: notify.NewMute(func() time.Time { return now }),
		AllowedChatIDs: ChatIDsFrom(cfg), AllowedUserIDs: UserIDsFrom(cfg), Logger: logger, Now: func() time.Time { return now }})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for len(srv.CallsTo("sendMessage")) < 1 || len(srv.CallsTo("getUpdates")) < 3 {
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for reply")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if sent := srv.CallsTo("sendMessage"); len(sent) != 1 {
		t.Fatalf("replies = %d, want 1 (only the allowed user)", len(sent))
	}
	if rs := store.savedResolutions(); len(rs) != 1 || rs[0].Note != "풀 확대" {
		t.Fatalf("resolutions = %+v", rs)
	}
	logMu.Lock()
	defer logMu.Unlock()
	if s := logBuf.String(); strings.Contains(s, "secret-from") || strings.Contains(s, token) {
		t.Fatalf("log leaks message text or token:\n%s", s)
	}
}
