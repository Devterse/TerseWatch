package notify

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

const migratedBody = `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-1001234567890}}`

// B2: a basic group upgraded to a supergroup answers with 400 and
// parameters.migrate_to_chat_id. The new id is decoded, put into the error
// (so the self-health reason carries the fix) and logged at Error once per
// chat; it is never used automatically.
func TestTelegramSupergroupMigration(t *testing.T) {
	srv := testutil.NewTelegramServer(t, testToken, testutil.WithHandler(func(c testutil.TelegramCall) (int, string) {
		if c.ChatID() == -42 {
			return 400, migratedBody
		}
		return 200, `{"ok":true,"result":{"message_id":7}}`
	}))
	logger, buf, mu := captureLogger()
	var hookErrs []error
	tg := NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{-42}}, testToken, srv.Client(), logger,
		WithOutcomeHook(func(err error) { hookErrs = append(hookErrs, err) }))

	for range 3 {
		_, err := tg.SendTracked(context.Background(), domain.AlertMessage{Text: "x"})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.MigrateToChatID != -1001234567890 {
			t.Fatalf("err = %v, want APIError with MigrateToChatID", err)
		}
		if !strings.Contains(err.Error(), "set telegram.chat_ids to -1001234567890") {
			t.Fatalf("error must carry the fix hint: %v", err)
		}
	}
	_ = tg.Edit(context.Background(), domain.MessageRef{Channel: "telegram", ChatID: -42, MessageID: 1}, domain.AlertMessage{Text: "y"})

	if len(hookErrs) == 0 || hookErrs[0] == nil || !strings.Contains(hookErrs[0].Error(), "set telegram.chat_ids to -1001234567890") {
		t.Fatalf("self-health reason must include the new chat id: %v", hookErrs)
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if n := strings.Count(out, "upgraded to a supergroup and has a new chat id"); n != 1 {
		t.Fatalf("migration must be logged once per chat, got %d:\n%s", n, out)
	}
	for _, want := range []string{"level=ERROR", "chat_id=-42", "new_chat_id=-1001234567890", "set telegram.chat_ids to -1001234567890 instead of -42"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log must contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, testToken) {
		t.Fatal("token leaked into logs")
	}
}

// With several failing chats, the migrated chat's error comes first, so the
// hint survives the self-health reason's length limit.
func TestTelegramMigrationErrorFirst(t *testing.T) {
	srv := testutil.NewTelegramServer(t, testToken, testutil.WithHandler(func(c testutil.TelegramCall) (int, string) {
		if c.ChatID() == -42 {
			return 400, migratedBody
		}
		return 500, `{"ok":false,"error_code":500,"description":"Internal Server Error: ` + strings.Repeat("x", 400) + `"}`
	}))
	var hookErr error
	tg := NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{-1, -2, -42}}, testToken, srv.Client(), nil,
		WithOutcomeHook(func(err error) { hookErr = err }))
	_, _ = tg.SendTracked(context.Background(), domain.AlertMessage{Text: "x"})
	if hookErr == nil || !strings.HasPrefix(hookErr.Error(), "chat -42: ") || !strings.Contains(hookErr.Error()[:200], "set telegram.chat_ids to -1001234567890") {
		t.Fatalf("migration error must come first: %v", hookErr)
	}
}

// A plain 400 carries no migration hint.
func TestAPIErrorWithoutMigration(t *testing.T) {
	e := &APIError{Method: "sendMessage", Code: 400, Description: "Bad Request: chat not found"}
	if strings.Contains(e.Error(), "supergroup") {
		t.Fatalf("unexpected hint: %v", e)
	}
}
