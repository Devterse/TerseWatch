// Package notify implements notification channels (Telegram), message
// rendering, alert muting, the morning health report and the external
// heartbeat.
//
// Telegram messages are sent as PLAIN TEXT (no parse_mode). Nothing is ever
// interpreted as HTML/Markdown, so user/evidence content needs no escaping
// and can never break formatting.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// MaxMessageLen is Telegram's message length limit (UTF-16 code units).
const MaxMessageLen = 4096

const (
	defaultRequestTimeout = 10 * time.Second
	maxRetryAfter         = 30 * time.Second
	// maxParallelChats bounds concurrent sendMessage calls of one SendTracked.
	maxParallelChats = 4
	maxResponseBytes = 4 << 20
	truncationMark   = "\n…(생략)"
)

// Telegram is a Notifier/EditableNotifier backed by the Telegram Bot API,
// called directly with net/http. The bot token is part of every request URL,
// therefore URLs are never logged and errors are sanitized.
type Telegram struct {
	base    string
	token   string
	chatIDs []int64
	hc      *http.Client
	log     *slog.Logger
	timeout time.Duration
	// onOutcome, when set, receives the final outcome of every SendTracked
	// and Edit (see WithOutcomeHook).
	onOutcome func(err error)
	// onPollOutcome, when set, receives the outcome of getUpdates polls
	// (see WithPollOutcomeHook).
	onPollOutcome func(err error)

	// migrated records chats already reported as upgraded to a supergroup
	// (logged once per chat). Guarded by mu.
	mu       sync.Mutex
	migrated map[int64]bool
}

// TelegramOption configures a Telegram notifier.
type TelegramOption func(*Telegram)

// WithOutcomeHook makes the client report the final outcome (after its own
// retry) of every send and edit to fn, e.g. selfhealth.Tracker.Record:
//   - SendTracked: success when at least one chat received the message (one
//     bad chat while others work is a per-chat problem, not a broken
//     channel); otherwise the joined error of the chats that failed for a
//     reason other than cancellation. When every failed chat was cancelled
//     (shutdown) nothing is reported.
//   - Edit: success also for "message is not modified" and any other 400
//     (e.g. the message was deleted): the API was reachable and the token
//     valid. 401/403/429, 5xx and transport errors are failures; a
//     cancelled edit is not reported.
//
// Polls are not reported here (see WithPollOutcomeHook): a successful poll
// says nothing about whether alerts reach their chats.
//
// fn must not block; errors passed to it are already sanitized.
func WithOutcomeHook(fn func(err error)) TelegramOption {
	return func(t *Telegram) { t.onOutcome = fn }
}

// WithPollOutcomeHook makes GetUpdates report to fn: success on a successful
// poll, failure only on 401/403/404 (invalid, revoked or blocked token).
// Other poll errors (transport, timeouts, cancellation, 409, 429, 5xx) are
// transient for polling and not reported. Record it under its own
// component, apart from WithOutcomeHook's, so a working token cannot hide
// failing alert sends. fn must not block; errors are already sanitized.
func WithPollOutcomeHook(fn func(err error)) TelegramOption {
	return func(t *Telegram) { t.onPollOutcome = fn }
}

var _ domain.EditableNotifier = (*Telegram)(nil)

// NewTelegram builds a Telegram notifier. cfg.APIBase defaults to
// https://api.telegram.org. hc may be nil (a client without global timeout
// is used; every request carries its own context timeout).
func NewTelegram(cfg config.TelegramConfig, token string, hc *http.Client, logger *slog.Logger, opts ...TelegramOption) *Telegram {
	if hc == nil {
		hc = &http.Client{}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	base := strings.TrimRight(cfg.APIBase, "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	t := &Telegram{
		base:    base,
		token:   token,
		chatIDs: append([]int64(nil), cfg.ChatIDs...),
		hc:      hc,
		log:     logger,
		timeout: defaultRequestTimeout,
	}
	for _, o := range opts {
		o(t)
	}
	return t
}

// pollOutcome records a failed getUpdates only when it is definitive about
// the token (401/403/404: revoked, blocked or invalid), so a revoked token is
// noticed during quiet periods without alerts. Transport errors, timeouts,
// cancellation, 409, 429 and 5xx are transient for polling and not recorded.
func (t *Telegram) pollOutcome(err error) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return
	}
	switch apiErr.Code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		if t.onPollOutcome != nil {
			t.onPollOutcome(err)
		}
	}
}

// outcome reports a send/edit outcome. A cancelled operation (shutdown,
// caller gone) says nothing about the channel and is not reported.
func (t *Telegram) outcome(err error) {
	if t.onOutcome == nil || (err != nil && errors.Is(err, context.Canceled)) {
		return
	}
	t.onOutcome(err)
}

// Name implements domain.Notifier.
func (t *Telegram) Name() string { return "telegram" }

// Send implements domain.Notifier.
func (t *Telegram) Send(ctx context.Context, msg domain.AlertMessage) error {
	_, err := t.SendTracked(ctx, msg)
	return err
}

// SendTracked sends msg to msg.ChatID, or to every configured chat when
// msg.ChatID == 0, and returns references to the sent messages in the order
// of the configured chats. Chats are sent to concurrently (at most
// maxParallelChats at a time) and each request has its own timeout, so one
// slow or hanging chat does not use up the time of the others. A failure for
// one chat does not prevent sending to the others.
func (t *Telegram) SendTracked(ctx context.Context, msg domain.AlertMessage) ([]domain.MessageRef, error) {
	chats := t.chatIDs
	if msg.ChatID != 0 {
		chats = []int64{msg.ChatID}
	}
	if len(chats) == 0 {
		return nil, errors.New("telegram: no chat ids configured")
	}
	text := TruncateText(msg.Text, MaxMessageLen)
	reply := msg.ReplyTo != 0 && msg.ChatID != 0

	refs := make([]domain.MessageRef, len(chats))
	errs := make([]error, len(chats))
	sem := make(chan struct{}, maxParallelChats)
	var wg sync.WaitGroup
	for i, chat := range chats {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[i] = fmt.Errorf("chat %d: %w", chat, ctx.Err())
				return
			}
			id, err := t.sendOne(ctx, chat, text, msg.ReplyTo, reply)
			if err != nil {
				errs[i] = fmt.Errorf("chat %d: %w", chat, err)
				return
			}
			refs[i] = domain.MessageRef{Channel: t.Name(), ChatID: chat, MessageID: id}
		}()
	}
	wg.Wait()
	out := make([]domain.MessageRef, 0, len(chats))
	for i := range refs {
		if errs[i] == nil {
			out = append(out, refs[i])
		}
	}
	err := errors.Join(errs...)
	if len(out) > 0 {
		t.outcome(nil)
	} else {
		// A chat cancelled at shutdown must not hide a real error of
		// another chat: report only the non-cancellation errors.
		// A chat upgraded to a supergroup goes first: its fix hint must
		// survive the self-health reason's length limit.
		var failed []error
		for _, e := range errs {
			if e != nil && !errors.Is(e, context.Canceled) {
				if isMigration(e) {
					failed = append([]error{e}, failed...)
				} else {
					failed = append(failed, e)
				}
			}
		}
		if len(failed) > 0 {
			t.outcome(errors.Join(failed...))
		}
	}
	return out, err
}

// sendOne sends text to one chat and returns the new message id.
func (t *Telegram) sendOne(ctx context.Context, chat int64, text string, replyTo int64, reply bool) (int64, error) {
	req := map[string]any{
		"chat_id":                  chat,
		"text":                     text,
		"disable_web_page_preview": true,
	}
	if reply {
		req["reply_parameters"] = map[string]any{"message_id": replyTo, "allow_sending_without_reply": true}
	}
	var res struct {
		MessageID int64 `json:"message_id"`
	}
	if err := t.call(ctx, "sendMessage", req, &res); err != nil {
		t.noteMigration(chat, err)
		return 0, err
	}
	return res.MessageID, nil
}

// isMigration reports whether err says the chat was upgraded to a
// supergroup.
func isMigration(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.MigrateToChatID != 0
}

// noteMigration logs, once per chat, that chat was upgraded to a supergroup
// (Telegram then rejects it with 400 and parameters.migrate_to_chat_id). The
// new id is not used automatically: the chat lists are a security boundary
// the operator changes.
func (t *Telegram) noteMigration(chat int64, err error) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.MigrateToChatID == 0 {
		return
	}
	t.mu.Lock()
	seen := t.migrated[chat]
	if !seen {
		if t.migrated == nil {
			t.migrated = map[int64]bool{}
		}
		t.migrated[chat] = true
	}
	t.mu.Unlock()
	if seen {
		return
	}
	t.log.Error("telegram group chat was upgraded to a supergroup and has a new chat id; messages to the old id fail",
		"chat_id", chat, "new_chat_id", apiErr.MigrateToChatID,
		"fix", fmt.Sprintf("set telegram.chat_ids to %d instead of %d (and telegram.allowed_chat_ids, if set) and restart", apiErr.MigrateToChatID, chat))
}

// Edit replaces the text of a previously sent message (editMessageText).
// "message is not modified" is treated as success.
func (t *Telegram) Edit(ctx context.Context, ref domain.MessageRef, msg domain.AlertMessage) error {
	req := map[string]any{
		"chat_id":                  ref.ChatID,
		"message_id":               ref.MessageID,
		"text":                     TruncateText(msg.Text, MaxMessageLen),
		"disable_web_page_preview": true,
	}
	err := t.call(ctx, "editMessageText", req, nil)
	t.noteMigration(ref.ChatID, err)
	var apiErr *APIError
	if errors.As(err, &apiErr) && strings.Contains(apiErr.Description, "message is not modified") {
		t.outcome(nil)
		return nil
	}
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusBadRequest {
		t.outcome(nil)
	} else {
		t.outcome(err)
	}
	return err
}

// Update is an incoming Telegram message relevant to the bot.
type Update struct {
	UpdateID  int64
	ChatID    int64
	MessageID int64
	Text      string
	Date      time.Time // message send time (zero if unknown)
	// UserID is message.from.id, the sender (0 when the message has no
	// "from", e.g. a channel post).
	UserID int64
	// FromBot is message.from.is_bot: the sender is a bot.
	FromBot bool
	// SenderChat: message.sender_chat is set (sent on behalf of a channel
	// or anonymously for a chat, e.g. a linked-channel post).
	SenderChat bool
	// AutoForward is message.is_automatic_forward (a channel post
	// auto-forwarded into its linked discussion group).
	AutoForward bool
}

// GetUpdates long-polls getUpdates. timeout is the server-side long-poll
// duration; the HTTP request deadline is timeout+10s.
func (t *Telegram) GetUpdates(ctx context.Context, offset int64, timeout time.Duration) ([]Update, error) {
	secs := int(timeout / time.Second)
	if secs < 0 {
		secs = 0
	}
	req := map[string]any{
		"offset":          offset,
		"timeout":         secs,
		"allowed_updates": []string{"message"},
	}
	var raw []struct {
		UpdateID int64 `json:"update_id"`
		Message  *struct {
			MessageID int64  `json:"message_id"`
			Date      int64  `json:"date"`
			Text      string `json:"text"`
			Chat      struct {
				ID int64 `json:"id"`
			} `json:"chat"`
			From *struct {
				ID    int64 `json:"id"`
				IsBot bool  `json:"is_bot"`
			} `json:"from"`
			SenderChat         *struct{} `json:"sender_chat"`
			IsAutomaticForward bool      `json:"is_automatic_forward"`
		} `json:"message"`
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+defaultRequestTimeout)
	defer cancel()
	if err := t.callNoTimeout(ctx, "getUpdates", req, &raw); err != nil {
		t.pollOutcome(err)
		return nil, err
	}
	if t.onPollOutcome != nil {
		t.onPollOutcome(nil)
	}
	out := make([]Update, 0, len(raw))
	for _, r := range raw {
		u := Update{UpdateID: r.UpdateID}
		if r.Message != nil {
			u.ChatID = r.Message.Chat.ID
			u.MessageID = r.Message.MessageID
			u.Text = r.Message.Text
			u.SenderChat = r.Message.SenderChat != nil
			u.AutoForward = r.Message.IsAutomaticForward
			if r.Message.From != nil {
				u.UserID = r.Message.From.ID
				u.FromBot = r.Message.From.IsBot
			}
			if r.Message.Date > 0 {
				u.Date = time.Unix(r.Message.Date, 0)
			}
		}
		out = append(out, u)
	}
	return out, nil
}

// APIError is a Telegram API level error (ok=false).
type APIError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  time.Duration
	// MigrateToChatID is parameters.migrate_to_chat_id: the group was
	// upgraded to a supergroup with this new chat id (0 if not given).
	MigrateToChatID int64
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("telegram %s: api error %d: %s", e.Method, e.Code, e.Description)
	if e.MigrateToChatID != 0 {
		s += fmt.Sprintf(" (group upgraded to a supergroup: set telegram.chat_ids to %d)", e.MigrateToChatID)
	}
	return s
}

// sanitizedError hides anything that may contain the request URL (and thus
// the bot token) while keeping the underlying cause for errors.Is.
type sanitizedError struct {
	msg string
	err error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.err }

// call performs one API call; each attempt has its own t.timeout.
func (t *Telegram) call(ctx context.Context, method string, payload, out any) error {
	return t.callAttempts(ctx, method, payload, out, t.timeout)
}

// callNoTimeout performs one API call bounded only by ctx.
func (t *Telegram) callNoTimeout(ctx context.Context, method string, payload, out any) error {
	return t.callAttempts(ctx, method, payload, out, 0)
}

// callAttempts performs one API call, retrying once on 429 with retry_after.
// perAttempt > 0 bounds each HTTP attempt separately, so the retry gets a
// fresh request timeout. The retry is skipped (the 429 is returned at once)
// when retry_after exceeds maxRetryAfter or would outlast ctx's deadline:
// waiting would only end in a context error.
func (t *Telegram) callAttempts(ctx context.Context, method string, payload, out any, perAttempt time.Duration) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("telegram %s: encode: %w", method, err)
	}
	for attempt := 0; ; attempt++ {
		err := t.attempt(ctx, method, body, out, perAttempt)
		var apiErr *APIError
		if attempt > 0 || !errors.As(err, &apiErr) || apiErr.Code != http.StatusTooManyRequests || apiErr.RetryAfter <= 0 {
			return err
		}
		wait := apiErr.RetryAfter
		if wait > maxRetryAfter {
			return fmt.Errorf("telegram %s: retry_after %s exceeds %s: %w", method, wait, maxRetryAfter, err)
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= wait {
			return fmt.Errorf("telegram %s: retry_after %s exceeds the remaining deadline: %w", method, wait, err)
		}
		t.log.Warn("telegram rate limited, retrying once", "method", method, "retry_after", wait)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("telegram %s: waiting for retry: %w", method, ctx.Err())
		case <-timer.C:
		}
	}
}

func (t *Telegram) attempt(ctx context.Context, method string, body []byte, out any, perAttempt time.Duration) error {
	if perAttempt > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, perAttempt)
		defer cancel()
	}
	return t.do(ctx, method, body, out)
}

func (t *Telegram) do(ctx context.Context, method string, body []byte, out any) error {
	endpoint := t.base + "/bot" + t.token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return t.sanitize(method, "build request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.hc.Do(req)
	if err != nil {
		return t.sanitize(method, "request", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return t.sanitize(method, "read response", err)
	}
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  *struct {
			RetryAfter      int   `json:"retry_after"`
			MigrateToChatID int64 `json:"migrate_to_chat_id"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("telegram %s: http %d: decode response: %w", method, resp.StatusCode, err)
	}
	if !env.OK {
		code := env.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		e := &APIError{Method: method, Code: code, Description: t.redact(env.Description)}
		if env.Parameters != nil {
			if env.Parameters.RetryAfter > 0 {
				e.RetryAfter = time.Duration(env.Parameters.RetryAfter) * time.Second
			}
			e.MigrateToChatID = env.Parameters.MigrateToChatID
		}
		return e
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("telegram %s: decode result: %w", method, err)
		}
	}
	return nil
}

// sanitize strips the URL from *url.Error and redacts the token anywhere.
func (t *Telegram) sanitize(method, op string, err error) error {
	inner := err
	var ue *url.Error
	if errors.As(err, &ue) {
		inner = ue.Err
	}
	return &sanitizedError{
		msg: fmt.Sprintf("telegram %s: %s: %s", method, op, t.redact(inner.Error())),
		err: inner,
	}
}

func (t *Telegram) redact(s string) string {
	if t.token == "" {
		return s
	}
	return strings.ReplaceAll(s, t.token, "[REDACTED]")
}

// TruncateText shortens s so that it fits in maxUnits UTF-16 code units
// (Telegram's unit), cutting on a rune boundary and appending a marker.
func TruncateText(s string, maxUnits int) string {
	if utf16Len(s) <= maxUnits {
		return s
	}
	limit := maxUnits - utf16Len(truncationMark)
	if limit < 0 {
		limit = 0
	}
	n := 0
	cut := len(s)
	for i, r := range s {
		w := utf16.RuneLen(r)
		if n+w > limit {
			cut = i
			break
		}
		n += w
	}
	return s[:cut] + truncationMark
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// BotUser is the bot's own account as returned by getMe.
type BotUser struct {
	ID       int64
	Username string // without "@"
	// CanReadAllGroupMessages is getMe's can_read_all_group_messages:
	// false means privacy mode is on, so in groups only commands (/cmd,
	// /cmd@bot) and replies to the bot's own messages reach it.
	CanReadAllGroupMessages bool
}

// GetMe returns the bot's own account (getMe), bounded by the request
// timeout. Errors are sanitized like every other call.
func (t *Telegram) GetMe(ctx context.Context) (BotUser, error) {
	var raw struct {
		ID                      int64  `json:"id"`
		Username                string `json:"username"`
		CanReadAllGroupMessages bool   `json:"can_read_all_group_messages"`
	}
	if err := t.call(ctx, "getMe", map[string]any{}, &raw); err != nil {
		return BotUser{}, err
	}
	return BotUser{ID: raw.ID, Username: raw.Username, CanReadAllGroupMessages: raw.CanReadAllGroupMessages}, nil
}

// ChatIDs returns a copy of the configured chat ids, so callers (incident
// reminders) can reach a chat that has no reference to an earlier message.
func (t *Telegram) ChatIDs() []int64 { return append([]int64(nil), t.chatIDs...) }
