package notify

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/selfhealth"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

// outcomes records the errors passed to a Telegram outcome hook.
type outcomes struct {
	mu   sync.Mutex
	errs []error
}

func (o *outcomes) record(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.errs = append(o.errs, err)
}

func (o *outcomes) take() []error {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := o.errs
	o.errs = nil
	return out
}

func TestTelegramOutcomeHook(t *testing.T) {
	srv := newFakeTG(t)
	var o outcomes
	tg := NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{-1, -2}}, testToken, srv.Client(), nil, WithOutcomeHook(o.record))
	ctx := context.Background()

	check := func(name string, wantErr bool) {
		t.Helper()
		got := o.take()
		if len(got) != 1 {
			t.Fatalf("%s: %d outcomes recorded, want exactly 1: %v", name, len(got), got)
		}
		if (got[0] != nil) != wantErr {
			t.Fatalf("%s: outcome = %v, wantErr %v", name, got[0], wantErr)
		}
		if got[0] != nil && strings.Contains(got[0].Error(), testToken) {
			t.Fatalf("%s: outcome leaks token: %v", name, got[0])
		}
	}

	// All chats OK.
	if err := tg.Send(ctx, domain.AlertMessage{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	check("all ok", false)

	// One bad chat (400 chat not found) while the other succeeds: success.
	srv.SetHandler(func(c testutil.TelegramCall) (int, string) {
		if c.Method == "sendMessage" && c.ChatID() == -2 {
			return 400, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`
		}
		return 0, ""
	})
	if err := tg.Send(ctx, domain.AlertMessage{Text: "hi"}); err == nil {
		t.Fatal("per-chat error must still be returned")
	}
	check("one bad chat", false)

	// Token revoked: every chat fails with 401 -> failure.
	srv.SetHandler(func(testutil.TelegramCall) (int, string) {
		return 401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`
	})
	if err := tg.Send(ctx, domain.AlertMessage{Text: "hi"}); err == nil {
		t.Fatal("want error")
	}
	check("token revoked", true)

	// Edit: 401 is a failure.
	ref := domain.MessageRef{ChatID: -1, MessageID: 5}
	if err := tg.Edit(ctx, ref, domain.AlertMessage{Text: "x"}); err == nil {
		t.Fatal("want error")
	}
	check("edit 401", true)

	// Edit: 400 (message deleted / not modified) is not a channel failure.
	srv.SetHandler(func(testutil.TelegramCall) (int, string) {
		return 400, `{"ok":false,"error_code":400,"description":"Bad Request: message to edit not found"}`
	})
	if err := tg.Edit(ctx, ref, domain.AlertMessage{Text: "x"}); err == nil {
		t.Fatal("want error returned to caller")
	}
	check("edit 400", false)
	srv.SetHandler(func(testutil.TelegramCall) (int, string) {
		return 400, `{"ok":false,"error_code":400,"description":"Bad Request: message is not modified"}`
	})
	if err := tg.Edit(ctx, ref, domain.AlertMessage{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	check("edit not modified", false)

	// Edit: 5xx is a failure; success clears it.
	srv.SetHandler(func(testutil.TelegramCall) (int, string) {
		return 502, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`
	})
	_ = tg.Edit(ctx, ref, domain.AlertMessage{Text: "x"})
	check("edit 502", true)
	srv.SetHandler(nil)
	if err := tg.Edit(ctx, ref, domain.AlertMessage{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	check("edit ok", false)

	// Unreachable API (transport error): failure, sanitized.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	tg2 := NewTelegram(config.TelegramConfig{APIBase: deadURL, ChatIDs: []int64{1}}, testToken, nil, nil, WithOutcomeHook(o.record))
	if err := tg2.Send(ctx, domain.AlertMessage{Text: "hi"}); err == nil {
		t.Fatal("want error")
	}
	check("unreachable", true)

	// Polls are never reported to the send/edit hook.
	if _, err := tg.GetUpdates(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	srv.SetHandler(func(testutil.TelegramCall) (int, string) {
		return 401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`
	})
	_, _ = tg.GetUpdates(ctx, 0, 0)
	srv.SetHandler(nil)
	if got := o.take(); len(got) != 0 {
		t.Fatalf("poll outcomes reported to the send hook: %v", got)
	}

	// Without a hook nothing panics.
	if err := newTG(srv, 1).Send(ctx, domain.AlertMessage{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
}

func TestMuteNeverSuppressesSelf(t *testing.T) {
	m := NewMute(nil)
	m.MuteFor(time.Hour)
	if m.Suppresses(domain.MsgSelf) {
		t.Fatal("mute must not suppress MsgSelf")
	}
	if !m.Suppresses(domain.MsgIncident) {
		t.Fatal("sanity: incident suppressed while muted")
	}
}

type hbReq struct {
	method, path, body, ctype string
}

func hbServer(t *testing.T) (*httptest.Server, func() []hbReq) {
	t.Helper()
	var mu sync.Mutex
	var reqs []hbReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, hbReq{r.Method, r.URL.RequestURI(), string(b), r.Header.Get("Content-Type")})
		mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	return srv, func() []hbReq {
		mu.Lock()
		defer mu.Unlock()
		out := reqs
		reqs = nil
		return out
	}
}

func TestHeartbeatHealthy(t *testing.T) {
	srv, reqs := hbServer(t)
	h := NewHeartbeat(srv.URL+"/ping/uuid-secret", time.Minute, srv.Client(), nil,
		WithHealth(func() (bool, string) { return true, "" }))
	if err := h.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := reqs()
	if len(got) != 1 || got[0].method != http.MethodGet || got[0].path != "/ping/uuid-secret" || got[0].body != "" {
		t.Fatalf("reqs = %+v", got)
	}
}

func TestHeartbeatUnhealthyPingsFail(t *testing.T) {
	srv, reqs := hbServer(t)
	healthy := false
	var mu sync.Mutex
	reason := "telegram: telegram sendMessage: api error 401: Unauthorized 123456:SECRET-TOKEN-abcdef user@example.com " + strings.Repeat("가", 1000)
	mask := func(s string) string {
		return strings.ReplaceAll(RedactSecret(s, testToken), "user@example.com", "<email>")
	}
	h := NewHeartbeat(srv.URL+"/ping/uuid-secret/", time.Minute, srv.Client(), nil,
		WithHealth(func() (bool, string) {
			mu.Lock()
			defer mu.Unlock()
			return healthy, reason
		}), WithMask(mask))
	if err := h.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := reqs()
	if len(got) != 1 {
		t.Fatalf("reqs = %+v", got)
	}
	r := got[0]
	if r.method != http.MethodPost || r.path != "/ping/uuid-secret/fail" || !strings.HasPrefix(r.ctype, "text/plain") {
		t.Fatalf("fail ping = %+v", r)
	}
	if strings.Contains(r.body, testToken) || strings.Contains(r.body, "user@example.com") {
		t.Fatalf("body not masked: %q", r.body)
	}
	if !strings.Contains(r.body, "[REDACTED]") || !strings.Contains(r.body, "<email>") || !strings.HasPrefix(r.body, "telegram: ") {
		t.Fatalf("body = %q", r.body)
	}
	if len(r.body) > maxFailBodyBytes || !strings.HasSuffix(r.body, "가") {
		t.Fatalf("body len %d not truncated on a rune boundary", len(r.body))
	}

	// Back to healthy: normal ping again.
	mu.Lock()
	healthy = true
	mu.Unlock()
	if err := h.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := reqs(); len(got) != 1 || got[0].method != http.MethodGet || got[0].path != "/ping/uuid-secret/" {
		t.Fatalf("reqs = %+v", got)
	}
}

func TestHeartbeatFailURLKeepsQueryAndHidesURLInErrors(t *testing.T) {
	u, err := failURL("https://hc.example/ping/abc?create=1")
	if err != nil || u != "https://hc.example/ping/abc/fail?create=1" {
		t.Fatalf("failURL = %q, %v", u, err)
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL + "/ping/uuid-secret"
	dead.Close()
	h := NewHeartbeat(deadURL, time.Minute, nil, nil, WithHealth(func() (bool, string) { return false, "storage: x" }))
	err = h.Ping(context.Background())
	if err == nil || strings.Contains(err.Error(), "uuid-secret") {
		t.Fatalf("err = %v", err)
	}
}

// getUpdates: only definitive token errors (401/403/404) count as
// telegram_token failures; transient poll errors are ignored; a successful
// poll recovers.
func TestGetUpdatesOutcomeDrivesHeartbeat(t *testing.T) {
	const failAfter = 3
	srv := newFakeTG(t)
	tr := selfhealth.New(failAfter)
	tg := NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{1}}, testToken, srv.Client(), nil,
		WithPollOutcomeHook(func(err error) { tr.Record(selfhealth.ComponentTelegramToken, err) }))
	hb, reqs := hbServer(t)
	h := NewHeartbeat(hb.URL+"/ping/uuid", time.Minute, hb.Client(), nil,
		WithHealth(tr.Status), WithMask(func(s string) string { return RedactSecret(s, testToken) }))
	ctx := context.Background()
	poll := func() { _, _ = tg.GetUpdates(ctx, 0, 0) }
	respond := func(status int, body string) {
		srv.SetHandler(func(c testutil.TelegramCall) (int, string) {
			if c.Method == "getUpdates" {
				return status, body
			}
			return 0, ""
		})
	}
	ping := func() hbReq {
		t.Helper()
		if err := h.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		got := reqs()
		if len(got) != 1 {
			t.Fatalf("reqs = %+v", got)
		}
		return got[0]
	}

	// Transient poll errors never change status, however many.
	for _, tc := range []struct {
		status int
		body   string
	}{
		{409, `{"ok":false,"error_code":409,"description":"Conflict: terminated by other getUpdates request"}`},
		{429, `{"ok":false,"error_code":429,"description":"Too Many Requests"}`},
		{502, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`},
		{500, `not json`},
	} {
		respond(tc.status, tc.body)
		for range failAfter + 2 {
			poll()
		}
		if ok, r := tr.Status(); !ok {
			t.Fatalf("status %d: unhealthy %q", tc.status, r)
		}
	}
	// Cancelled poll: not recorded.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	for range failAfter + 2 {
		_, _ = tg.GetUpdates(cctx, 0, 0)
	}
	if ok, _ := tr.Status(); !ok {
		t.Fatal("cancelled polls must not count")
	}
	if r := ping(); r.method != http.MethodGet {
		t.Fatalf("healthy ping = %+v", r)
	}

	// Revoked token: 401 x fail_after -> unhealthy, heartbeat /fail.
	respond(401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
	for range failAfter - 1 {
		poll()
	}
	if ok, _ := tr.Status(); !ok {
		t.Fatal("unhealthy before fail_after")
	}
	poll()
	ok, reason := tr.Status()
	if ok || !strings.HasPrefix(reason, "telegram_token: ") || !strings.Contains(reason, "401") {
		t.Fatalf("status = %v %q", ok, reason)
	}
	r := ping()
	if r.method != http.MethodPost || r.path != "/ping/uuid/fail" || !strings.Contains(r.body, "401") || strings.Contains(r.body, testToken) {
		t.Fatalf("fail ping = %+v", r)
	}

	// A transient error while failing keeps it failing; 403 and 404 also count.
	respond(502, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`)
	poll()
	if ok, _ := tr.Status(); ok {
		t.Fatal("transient error must not recover")
	}
	for _, code := range []int{403, 404} {
		tr2 := selfhealth.New(1)
		tg2 := NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{1}}, testToken, srv.Client(), nil,
			WithPollOutcomeHook(func(err error) { tr2.Record(selfhealth.ComponentTelegramToken, err) }))
		respond(code, `{"ok":false,"error_code":`+strconv.Itoa(code)+`,"description":"x"}`)
		_, _ = tg2.GetUpdates(ctx, 0, 0)
		if ok, _ := tr2.Status(); ok {
			t.Fatalf("%d must count as failure", code)
		}
	}

	// A later successful poll recovers; heartbeat back to the normal ping.
	srv.SetHandler(nil)
	poll()
	if ok, r := tr.Status(); !ok {
		t.Fatalf("not recovered: %q", r)
	}
	if r := ping(); r.method != http.MethodGet || r.path != "/ping/uuid" {
		t.Fatalf("recovered ping = %+v", r)
	}
}

// wireTracker wires both hooks the way the daemon does.
func wireTracker(srv *testutil.TelegramServer, tr *selfhealth.Tracker, chats ...int64) *Telegram {
	return NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: chats}, testToken, srv.Client(), nil,
		WithOutcomeHook(func(err error) { tr.Record(selfhealth.ComponentTelegram, err) }),
		WithPollOutcomeHook(func(err error) { tr.Record(selfhealth.ComponentTelegramToken, err) }))
}

// Regression (review R2 finding 1): the bot was kicked from the alert chat,
// so every sendMessage fails with 403 while getUpdates keeps succeeding (the
// token is valid). Successful polls used to reset the telegram failure
// count, so fail_after was never reached and alerts stopped silently.
func TestPollSuccessDoesNotMaskSendFailures(t *testing.T) {
	srv := newFakeTG(t)
	srv.SetHandler(func(c testutil.TelegramCall) (int, string) {
		if c.Method == "sendMessage" {
			return 403, `{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked from the group chat"}`
		}
		return 0, ""
	})
	tr := selfhealth.New(3)
	tg := wireTracker(srv, tr, -100)
	ctx := context.Background()
	for range 10 {
		for range 2 {
			if err := tg.Send(ctx, domain.AlertMessage{Text: "alert"}); err == nil {
				t.Fatal("want send error")
			}
		}
		if _, err := tg.GetUpdates(ctx, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	ok, reason := tr.Status()
	if ok || !strings.HasPrefix(reason, "telegram: ") || !strings.Contains(reason, "403") || strings.Contains(reason, "telegram_token") {
		t.Fatalf("20 failed sends between successful polls: status = %v %q", ok, reason)
	}

	// A successful send recovers delivery.
	srv.SetHandler(nil)
	if err := tg.Send(ctx, domain.AlertMessage{Text: "alert"}); err != nil {
		t.Fatal(err)
	}
	if ok, r := tr.Status(); !ok {
		t.Fatalf("not recovered: %q", r)
	}

	// Conversely: a revoked token seen by polls is not cleared by a
	// successful send; only a successful poll clears it.
	srv.SetHandler(func(c testutil.TelegramCall) (int, string) {
		if c.Method == "getUpdates" {
			return 401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`
		}
		return 0, ""
	})
	for range 3 {
		_, _ = tg.GetUpdates(ctx, 0, 0)
	}
	if err := tg.Send(ctx, domain.AlertMessage{Text: "alert"}); err != nil {
		t.Fatal(err)
	}
	if ok, r := tr.Status(); ok || !strings.HasPrefix(r, "telegram_token: ") {
		t.Fatalf("status = %v %q", ok, r)
	}
	srv.SetHandler(nil)
	_, _ = tg.GetUpdates(ctx, 0, 0)
	if ok, r := tr.Status(); !ok {
		t.Fatalf("not recovered by a poll: %q", r)
	}
}

// Regression (review R2 finding 6): at shutdown one chat's send is
// cancelled while another chat fails for real (401). The joined error used
// to match context.Canceled, so the 401 was dropped; now it is reported, and
// a send where every chat was cancelled reports nothing.
func TestSendOutcomeIgnoresOnlyCancellation(t *testing.T) {
	srv := newFakeTG(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.SetHandler(func(c testutil.TelegramCall) (int, string) {
		if c.ChatID() == -2 {
			// Shutdown while chat -2 is in flight, after chat -1's 401.
			time.Sleep(300 * time.Millisecond)
			cancel()
			time.Sleep(200 * time.Millisecond)
			return 0, ""
		}
		return 401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`
	})
	var o outcomes
	tg := NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{-1, -2}}, testToken, srv.Client(), nil, WithOutcomeHook(o.record))
	if _, err := tg.SendTracked(ctx, domain.AlertMessage{Text: "x"}); err == nil {
		t.Fatal("want error")
	}
	got := o.take()
	if len(got) != 1 || got[0] == nil || !strings.Contains(got[0].Error(), "401") || errors.Is(got[0], context.Canceled) {
		t.Fatalf("outcomes = %v, want the 401 only", got)
	}

	// Every chat cancelled: nothing reported.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	_, _ = tg.SendTracked(cctx, domain.AlertMessage{Text: "x"})
	if got := o.take(); len(got) != 0 {
		t.Fatalf("cancelled send reported: %v", got)
	}
}
