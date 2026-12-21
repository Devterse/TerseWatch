package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

const testToken = "123456:SECRET-TOKEN-abcdef"

// newFakeTG starts a fake Bot API for testToken.
func newFakeTG(t *testing.T) *testutil.TelegramServer {
	return testutil.NewTelegramServer(t, testToken, testutil.WithFirstMessageID(101))
}

func newTG(srv *testutil.TelegramServer, chats ...int64) *Telegram {
	return NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: chats}, testToken, srv.Client(), nil)
}

// rateLimited is a 429 response with retry_after secs.
func rateLimited(description string, secs int) string {
	return fmt.Sprintf(`{"ok":false,"error_code":429,"description":%q,"parameters":{"retry_after":%d}}`, description, secs)
}

func captureLogger() (*slog.Logger, *bytes.Buffer, *sync.Mutex) {
	var buf bytes.Buffer
	mu := &sync.Mutex{}
	w := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf, mu
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestTelegramSendTrackedAllChatsAndEdit(t *testing.T) {
	f := newFakeTG(t)
	tg := newTG(f, -100, -200)

	refs, err := tg.SendTracked(context.Background(), domain.AlertMessage{Kind: domain.MsgIncident, Text: "hello <b>&"})
	if err != nil {
		t.Fatalf("SendTracked: %v", err)
	}
	if len(refs) != 2 || refs[0].ChatID != -100 || refs[1].ChatID != -200 || refs[0].Channel != "telegram" {
		t.Fatalf("refs = %+v", refs)
	}
	calls := f.Calls()
	if calls[0].Text() != "hello <b>&" {
		t.Errorf("plain text must be sent verbatim, got %q", calls[0].Text())
	}
	if _, ok := calls[0].Body["parse_mode"]; ok {
		t.Error("parse_mode must not be set (plain text)")
	}

	if err := tg.Edit(context.Background(), refs[0], domain.AlertMessage{Text: "edited"}); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	last := f.Calls()[2]
	if last.Method != "editMessageText" || last.Text() != "edited" || last.MessageID != refs[0].MessageID {
		t.Errorf("edit call = %+v", last)
	}

	// Explicit chat + reply.
	if err := tg.Send(context.Background(), domain.AlertMessage{Text: "r", ChatID: -100, ReplyTo: 9}); err != nil {
		t.Fatal(err)
	}
	c := f.Calls()[3]
	if c.ChatID() != -100 || c.Body["reply_parameters"] == nil {
		t.Errorf("reply call = %+v", c)
	}
}

func TestTelegramEditNotModifiedIsOK(t *testing.T) {
	f := newFakeTG(t)
	f.SetHandler(func(c testutil.TelegramCall) (int, string) {
		if c.Method == "editMessageText" {
			return 400, testutil.APIError(400, "Bad Request: message is not modified")
		}
		return 0, ""
	})
	tg := newTG(f)
	if err := tg.Edit(context.Background(), domain.MessageRef{ChatID: 1, MessageID: 2}, domain.AlertMessage{Text: "x"}); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

func TestTelegramTruncatesTo4096(t *testing.T) {
	f := newFakeTG(t)
	tg := newTG(f, 1)
	long := strings.Repeat("가나다😀", 2000)
	if err := tg.Send(context.Background(), domain.AlertMessage{Text: long}); err != nil {
		t.Fatal(err)
	}
	got := f.Calls()[0].Text()
	if !utf8.ValidString(got) {
		t.Fatal("truncated text is not valid UTF-8")
	}
	if n := utf16Len(got); n > MaxMessageLen {
		t.Fatalf("utf16 len %d > %d", n, MaxMessageLen)
	}
	if !strings.HasSuffix(got, truncationMark) {
		t.Error("missing truncation marker")
	}
}

func TestTelegram429RetriesOnce(t *testing.T) {
	f := newFakeTG(t)
	var n atomic.Int32
	f.SetHandler(func(testutil.TelegramCall) (int, string) {
		if n.Add(1) == 1 {
			return 429, rateLimited("Too Many Requests: retry after 1", 1)
		}
		return 0, ""
	})
	tg := newTG(f, 1)
	start := time.Now()
	if err := tg.Send(context.Background(), domain.AlertMessage{Text: "x"}); err != nil {
		t.Fatalf("expected success after retry: %v", err)
	}
	if len(f.Calls()) != 2 {
		t.Fatalf("calls = %d, want 2", len(f.Calls()))
	}
	if time.Since(start) < 900*time.Millisecond {
		t.Error("retry_after not respected")
	}
}

func TestTelegram429TwiceFails(t *testing.T) {
	f := newFakeTG(t)
	f.SetHandler(func(testutil.TelegramCall) (int, string) {
		return 429, rateLimited("Too Many Requests", 1)
	})
	tg := newTG(f, 1)
	if err := tg.Send(context.Background(), domain.AlertMessage{Text: "x"}); err == nil {
		t.Fatal("expected error")
	}
	if len(f.Calls()) != 2 {
		t.Fatalf("calls = %d, want exactly 2 (one retry)", len(f.Calls()))
	}
}

func TestTelegramTokenNeverInErrorsOrLogs(t *testing.T) {
	logger, buf, mu := captureLogger()

	// 1. Connection refused: url.Error would normally embed the URL.
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	tg := NewTelegram(config.TelegramConfig{APIBase: base, ChatIDs: []int64{1}}, testToken, nil, logger)
	err := tg.Send(context.Background(), domain.AlertMessage{Text: "x"})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "/bot") {
		t.Fatalf("error leaks URL/token: %v", err)
	}

	// 2. API error whose description echoes the token; 429 path logs.
	f := newFakeTG(t)
	f.SetHandler(func(testutil.TelegramCall) (int, string) {
		return 429, rateLimited("bad token "+testToken, 1)
	})
	tg2 := NewTelegram(config.TelegramConfig{APIBase: f.URL, ChatIDs: []int64{1}}, testToken, f.Client(), logger)
	err = tg2.Send(context.Background(), domain.AlertMessage{Text: "x"})
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("error leaks token: %v", err)
	}

	// 3. Timeout.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
		}
	}))
	defer slow.Close()
	defer slow.CloseClientConnections()
	tg3 := NewTelegram(config.TelegramConfig{APIBase: slow.URL, ChatIDs: []int64{1}}, testToken, slow.Client(), logger)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = tg3.Send(ctx, domain.AlertMessage{Text: "x"})
	if err == nil || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), slow.URL) {
		t.Fatalf("timeout error leaks: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(buf.String(), testToken) {
		t.Fatalf("log leaks token: %s", buf.String())
	}
}

func TestTelegramGetUpdates(t *testing.T) {
	f := newFakeTG(t)
	f.QueueUpdates(`[{"update_id":7,"message":{"message_id":55,"date":1766138400,"text":"/status","chat":{"id":-100}}}]`)
	tg := newTG(f)
	ups, err := tg.GetUpdates(context.Background(), 5, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ups) != 1 || ups[0].UpdateID != 7 || ups[0].ChatID != -100 || ups[0].MessageID != 55 || ups[0].Text != "/status" || ups[0].Date.Unix() != 1766138400 {
		t.Fatalf("updates = %+v", ups)
	}
	if off := f.Calls()[0].Offset(); off != 5 {
		t.Errorf("offset = %v", off)
	}
}

func TestTruncateText(t *testing.T) {
	if got := TruncateText("short", 10); got != "short" {
		t.Errorf("got %q", got)
	}
	s := strings.Repeat("😀", 10) // 20 utf16 units
	got := TruncateText(s, 15)
	if utf16Len(got) > 15 || !utf8.ValidString(got) {
		t.Errorf("bad truncation %q (%d)", got, utf16Len(got))
	}
}

func TestUTF16LenCountsSurrogatePairs(t *testing.T) {
	for s, want := range map[string]int{"": 0, "abc": 3, "가나": 2, "😀": 2, "a😀가": 4, "\xff": 1} {
		if got := utf16Len(s); got != want {
			t.Errorf("utf16Len(%q) = %d, want %d", s, got, want)
		}
	}
	// Invalid UTF-8 near the cut must not panic or exceed the limit.
	got := TruncateText(strings.Repeat("\xff", 20), 15)
	if utf16Len(got) > 15 {
		t.Errorf("bad truncation of invalid UTF-8: %q", got)
	}
}

// TestTelegramSlowChatDoesNotStarveOthers: chat -1 hangs until the caller's
// deadline; chat -2 must still get the message promptly, and refs keep the
// configured chat order.
func TestTelegramSlowChatDoesNotStarveOthers(t *testing.T) {
	release := make(chan struct{})
	gotB := make(chan time.Time, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		chat := int64(body["chat_id"].(float64))
		switch chat {
		case -1:
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		case -2:
			gotB <- time.Now()
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, -chat*10)
	}))
	defer srv.Close()
	defer close(release)
	tg := NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{-1, -2, -3}}, testToken, srv.Client(), nil)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	refs, err := tg.SendTracked(ctx, domain.AlertMessage{Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "chat -1") {
		t.Fatalf("want an error for the hanging chat, got %v", err)
	}
	select {
	case at := <-gotB:
		if d := at.Sub(start); d > 250*time.Millisecond {
			t.Errorf("chat -2 waited %s behind the hanging chat", d)
		}
	default:
		t.Fatal("chat -2 never received the message")
	}
	if len(refs) != 2 || refs[0].ChatID != -2 || refs[0].MessageID != 20 || refs[1].ChatID != -3 || refs[1].MessageID != 30 {
		t.Fatalf("refs = %+v", refs)
	}
}

// TestTelegramRefsKeepChatOrder: replies arrive in reverse order, refs do not.
func TestTelegramRefsKeepChatOrder(t *testing.T) {
	srv := testutil.NewTelegramServer(t, testToken, testutil.WithHandler(func(c testutil.TelegramCall) (int, string) {
		time.Sleep(time.Duration(10-c.ChatID()) * 5 * time.Millisecond) // chat 1 slowest
		return 200, fmt.Sprintf(`{"ok":true,"result":{"message_id":%d}}`, c.ChatID())
	}))
	chats := []int64{1, 2, 3, 4, 5, 6}
	tg := newTG(srv, chats...)
	refs, err := tg.SendTracked(context.Background(), domain.AlertMessage{Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != len(chats) {
		t.Fatalf("refs = %+v", refs)
	}
	for i, r := range refs {
		if r.ChatID != chats[i] || r.MessageID != chats[i] {
			t.Fatalf("refs out of order: %+v", refs)
		}
	}
}

// TestTelegramBoundedChatConcurrency: at most maxParallelChats requests are
// in flight at once.
func TestTelegramBoundedChatConcurrency(t *testing.T) {
	var mu sync.Mutex
	inFlight, peak := 0, 0
	srv := testutil.NewTelegramServer(t, testToken, testutil.WithHandler(func(testutil.TelegramCall) (int, string) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		return 0, ""
	}))
	chats := make([]int64, 10)
	for i := range chats {
		chats[i] = int64(i + 1)
	}
	tg := newTG(srv, chats...)
	if _, err := tg.SendTracked(context.Background(), domain.AlertMessage{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if peak > maxParallelChats || peak < 2 {
		t.Fatalf("peak concurrency %d, want 2..%d", peak, maxParallelChats)
	}
}

// TestTelegram429RetryUsesFreshAttemptTimeout: the retry gets its own request
// timeout instead of sharing one budget with the retry_after wait.
func TestTelegram429RetryUsesFreshAttemptTimeout(t *testing.T) {
	f := newFakeTG(t)
	var n atomic.Int32
	f.SetHandler(func(testutil.TelegramCall) (int, string) {
		if n.Add(1) == 1 {
			return 429, rateLimited("Too Many Requests", 1)
		}
		return 0, ""
	})
	tg := newTG(f, 1)
	tg.timeout = 700 * time.Millisecond // shorter than retry_after: the old shared budget would expire while waiting
	if err := tg.Send(context.Background(), domain.AlertMessage{Text: "x"}); err != nil {
		t.Fatalf("expected success after retry: %v", err)
	}
	if len(f.Calls()) != 2 {
		t.Fatalf("calls = %d, want 2", len(f.Calls()))
	}
}

// TestTelegram429FailsFastPastDeadline: a retry_after that outlasts the
// caller's deadline is not waited for.
func TestTelegram429FailsFastPastDeadline(t *testing.T) {
	f := newFakeTG(t)
	f.SetHandler(func(testutil.TelegramCall) (int, string) {
		return 429, rateLimited("Too Many Requests", 5)
	})
	tg := newTG(f, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	err := tg.Send(ctx, domain.AlertMessage{Text: "x"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 429 {
		t.Fatalf("want the 429 APIError, got %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("waited %s for a retry that cannot fit", d)
	}
	if len(f.Calls()) != 1 {
		t.Fatalf("calls = %d, want 1", len(f.Calls()))
	}
}

func TestTelegramGetUpdatesParsesSender(t *testing.T) {
	f := newFakeTG(t)
	f.QueueUpdates(`[
		{"update_id":1,"message":{"message_id":1,"text":"/status","chat":{"id":-100},"from":{"id":4242,"is_bot":false,"first_name":"a"}}},
		{"update_id":2,"message":{"message_id":2,"text":"/status","chat":{"id":-100},"from":{"id":777,"is_bot":true}}},
		{"update_id":3,"message":{"message_id":3,"text":"/status","chat":{"id":-100}}}]`)
	tg := newTG(f)
	ups, err := tg.GetUpdates(context.Background(), 0, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ups) != 3 {
		t.Fatalf("updates = %+v", ups)
	}
	if ups[0].UserID != 4242 || ups[0].FromBot {
		t.Errorf("human sender = %+v", ups[0])
	}
	if ups[1].UserID != 777 || !ups[1].FromBot {
		t.Errorf("bot sender = %+v", ups[1])
	}
	if ups[2].UserID != 0 || ups[2].FromBot {
		t.Errorf("missing from = %+v", ups[2])
	}
}
