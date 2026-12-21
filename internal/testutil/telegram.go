// Package testutil holds test doubles shared by several packages' tests: a
// fake Telegram Bot API server and recording domain.Notifier /
// domain.EditableNotifier implementations.
//
// It is for tests only: import it from _test.go files, never from production
// code (TestOnlyImportedByTests enforces this). It must not import any
// TerseWatch package other than domain, so internal tests of notify, bot and
// incident can use it without import cycles.
package testutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TelegramCall is one request received by a TelegramServer.
type TelegramCall struct {
	Method string         // Bot API method, e.g. "sendMessage"
	Body   map[string]any // decoded JSON request body
	// MessageID is the id the server assigned (sendMessage) or the
	// message_id argument of the request (editMessageText, ...); 0 if none.
	MessageID int64
}

// Text returns the "text" argument ("" if absent).
func (c TelegramCall) Text() string {
	s, _ := c.Body["text"].(string)
	return s
}

// ChatID returns the "chat_id" argument (0 if absent).
func (c TelegramCall) ChatID() int64 { return c.int("chat_id") }

// Offset returns the "offset" argument of getUpdates (0 if absent).
func (c TelegramCall) Offset() int64 { return c.int("offset") }

func (c TelegramCall) int(key string) int64 {
	v, _ := c.Body[key].(float64)
	return int64(v)
}

// TelegramHandler overrides the response to one call. A zero status keeps
// the default response.
type TelegramHandler func(c TelegramCall) (status int, body string)

// TelegramServer is a fake Telegram Bot API (httptest). By default
// sendMessage answers with increasing message ids (starting at 1),
// editMessageText succeeds, getUpdates returns the queued batches one per
// call (an empty list once the queue is drained), getMe returns the bot
// TestBotUsername (id TestBotID) with privacy mode on (see WithBotPrivacy)
// and any other method fails with 400. Requests whose path does not carry the token get 404.
type TelegramServer struct {
	URL   string // base URL to use as config.TelegramConfig.APIBase
	Token string

	srv *httptest.Server

	mu      sync.Mutex
	calls   []TelegramCall
	nextID  int64
	handler TelegramHandler
	updates []string
	readAll bool // getMe can_read_all_group_messages
}

// Identity of the fake bot returned by getMe.
const (
	TestBotID       int64 = 4242
	TestBotUsername       = "tersewatch_test_bot"
)

// WithBotPrivacy sets getMe's can_read_all_group_messages: false (the
// default) is Telegram's privacy mode on.
func WithBotPrivacy(canReadAllGroupMessages bool) TelegramOption {
	return func(s *TelegramServer) { s.readAll = canReadAllGroupMessages }
}

// TelegramOption configures a TelegramServer.
type TelegramOption func(*TelegramServer)

// WithFirstMessageID makes the first sendMessage return id (default 1).
func WithFirstMessageID(id int64) TelegramOption {
	return func(s *TelegramServer) { s.nextID = id - 1 }
}

// WithHandler sets the initial response override (see SetHandler).
func WithHandler(h TelegramHandler) TelegramOption {
	return func(s *TelegramServer) { s.handler = h }
}

// NewTelegramServer starts a fake Bot API for token; it is closed when the
// test ends.
func NewTelegramServer(t testing.TB, token string, opts ...TelegramOption) *TelegramServer {
	t.Helper()
	s := &TelegramServer{Token: token}
	for _, o := range opts {
		o(s)
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	t.Cleanup(s.srv.Close)
	return s
}

// Client returns an HTTP client for the server.
func (s *TelegramServer) Client() *http.Client { return s.srv.Client() }

// SetHandler replaces the response override (nil restores the defaults).
// The handler runs outside the server's lock and may be called concurrently.
func (s *TelegramServer) SetHandler(h TelegramHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = h
}

// QueueUpdates appends one getUpdates batch: resultJSON is the JSON array
// returned as "result", e.g. `[{"update_id":1,"message":{...}}]`.
func (s *TelegramServer) QueueUpdates(resultJSON string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates = append(s.updates, resultJSON)
}

// Calls returns every request received so far, in arrival order.
func (s *TelegramServer) Calls() []TelegramCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]TelegramCall(nil), s.calls...)
}

// CallsTo returns the requests for one method, in arrival order.
func (s *TelegramServer) CallsTo(method string) []TelegramCall {
	var out []TelegramCall
	for _, c := range s.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// APIError renders a Bot API error response body (for handlers).
func APIError(code int, description string) string {
	b, _ := json.Marshal(description)
	return fmt.Sprintf(`{"ok":false,"error_code":%d,"description":%s}`, code, b)
}

func (s *TelegramServer) serve(w http.ResponseWriter, r *http.Request) {
	prefix := "/bot" + s.Token + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, APIError(http.StatusNotFound, "Not Found"))
		return
	}
	c := TelegramCall{Method: strings.TrimPrefix(r.URL.Path, prefix)}
	_ = json.NewDecoder(r.Body).Decode(&c.Body)
	c.MessageID = c.int("message_id")

	s.mu.Lock()
	if c.Method == "sendMessage" {
		s.nextID++
		c.MessageID = s.nextID
	}
	var batch string
	if c.Method == "getUpdates" && len(s.updates) > 0 {
		batch, s.updates = s.updates[0], s.updates[1:]
	}
	s.calls = append(s.calls, c)
	h := s.handler
	s.mu.Unlock()

	if h != nil {
		if code, body := h(c); code != 0 {
			w.WriteHeader(code)
			fmt.Fprint(w, body)
			return
		}
	}
	switch c.Method {
	case "sendMessage":
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, c.MessageID)
	case "editMessageText":
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	case "getMe":
		fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"is_bot":true,"first_name":"TerseWatch","username":%q,"can_read_all_group_messages":%t}}`,
			TestBotID, TestBotUsername, s.readAll)
	case "getUpdates":
		if batch == "" {
			batch = "[]"
		}
		fmt.Fprintf(w, `{"ok":true,"result":%s}`, batch)
	default:
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, APIError(http.StatusBadRequest, "unknown method"))
	}
}
