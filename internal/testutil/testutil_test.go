package testutil

import (
	"bytes"
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Devterse/TerseWatch/internal/domain"
)

const tok = "1:TOKEN"

func post(t *testing.T, s *TelegramServer, path, body string) (int, string) {
	t.Helper()
	resp, err := s.Client().Post(s.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestTelegramServerDefaults(t *testing.T) {
	s := NewTelegramServer(t, tok, WithFirstMessageID(101))
	if _, b := post(t, s, "/bot"+tok+"/sendMessage", `{"chat_id":-5,"text":"hi"}`); b != `{"ok":true,"result":{"message_id":101}}` {
		t.Errorf("sendMessage = %s", b)
	}
	if _, b := post(t, s, "/bot"+tok+"/editMessageText", `{"chat_id":-5,"message_id":101,"text":"x"}`); b != `{"ok":true,"result":true}` {
		t.Errorf("edit = %s", b)
	}
	s.QueueUpdates(`[{"update_id":3}]`)
	if _, b := post(t, s, "/bot"+tok+"/getUpdates", `{"offset":7}`); b != `{"ok":true,"result":[{"update_id":3}]}` {
		t.Errorf("getUpdates = %s", b)
	}
	if _, b := post(t, s, "/bot"+tok+"/getUpdates", `{}`); b != `{"ok":true,"result":[]}` {
		t.Errorf("drained getUpdates = %s", b)
	}
	if code, _ := post(t, s, "/bot"+tok+"/deleteMessage", `{}`); code != http.StatusBadRequest {
		t.Errorf("unknown method status %d", code)
	}
	if code, _ := post(t, s, "/botWRONG/sendMessage", `{}`); code != http.StatusNotFound {
		t.Errorf("wrong token status %d", code)
	}

	calls := s.Calls()
	if len(calls) != 5 {
		t.Fatalf("calls = %+v", calls)
	}
	if c := calls[0]; c.Method != "sendMessage" || c.Text() != "hi" || c.ChatID() != -5 || c.MessageID != 101 {
		t.Errorf("send call = %+v", c)
	}
	if c := calls[1]; c.MessageID != 101 {
		t.Errorf("edit call message id = %d", c.MessageID)
	}
	if calls[2].Offset() != 7 {
		t.Errorf("offset = %d", calls[2].Offset())
	}
	if n := len(s.CallsTo("getUpdates")); n != 2 {
		t.Errorf("getUpdates calls = %d", n)
	}
}

func TestTelegramServerGetMe(t *testing.T) {
	s := NewTelegramServer(t, tok)
	if _, b := post(t, s, "/bot"+tok+"/getMe", `{}`); !strings.Contains(b, `"username":"`+TestBotUsername+`"`) ||
		!strings.Contains(b, `"can_read_all_group_messages":false`) || !strings.Contains(b, `"id":4242`) {
		t.Errorf("getMe = %s", b)
	}
	s = NewTelegramServer(t, tok, WithBotPrivacy(true))
	if _, b := post(t, s, "/bot"+tok+"/getMe", `{}`); !strings.Contains(b, `"can_read_all_group_messages":true`) {
		t.Errorf("getMe with privacy off = %s", b)
	}
}

func TestTelegramServerHandler(t *testing.T) {
	s := NewTelegramServer(t, tok, WithHandler(func(c TelegramCall) (int, string) {
		if c.Method == "editMessageText" {
			return 400, APIError(400, `Bad Request: "x"`)
		}
		return 0, ""
	}))
	if code, b := post(t, s, "/bot"+tok+"/editMessageText", `{}`); code != 400 || b != `{"ok":false,"error_code":400,"description":"Bad Request: \"x\""}` {
		t.Errorf("override = %d %s", code, b)
	}
	if _, b := post(t, s, "/bot"+tok+"/sendMessage", `{}`); b != `{"ok":true,"result":{"message_id":1}}` {
		t.Errorf("default after override = %s", b)
	}
	s.SetHandler(nil)
	if code, _ := post(t, s, "/bot"+tok+"/editMessageText", `{}`); code != 200 {
		t.Errorf("handler not cleared: %d", code)
	}
}

func TestRecordingNotifiers(t *testing.T) {
	ctx := context.Background()
	n := NewNotifier("webhook")
	if err := n.Send(ctx, domain.AlertMessage{Text: "a"}); err != nil {
		t.Fatal(err)
	}
	n.SetSendErr(errors.New("boom"))
	if err := n.Send(ctx, domain.AlertMessage{Text: "b"}); err == nil {
		t.Fatal("want error")
	}
	if s := n.Sends(); len(s) != 1 || s[0].Text != "a" || n.Name() != "webhook" {
		t.Fatalf("sends = %+v", s)
	}

	e := NewEditableNotifier("telegram")
	refs, err := e.SendTracked(ctx, domain.AlertMessage{Text: "x"})
	if err != nil || len(refs) != 1 || refs[0] != (domain.MessageRef{Channel: "telegram", ChatID: -1, MessageID: 1}) {
		t.Fatalf("refs = %+v, %v", refs, err)
	}
	e.SetEditErr(errors.New("edit failed"))
	if err := e.Edit(ctx, refs[0], domain.AlertMessage{Text: "y"}); err == nil {
		t.Fatal("want edit error")
	}
	if ed := e.Edits(); len(ed) != 1 || ed[0].Ref != refs[0] || ed[0].Msg.Text != "y" {
		t.Fatalf("edits = %+v", ed)
	}
}

// TestOnlyImportedByTests: production code must never import testutil.
func TestOnlyImportedByTests(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Skip("module root not found")
	}
	modBytes, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := bytes.Cut(modBytes, []byte("\n"))
	self := strings.TrimSpace(strings.TrimPrefix(string(line), "module")) + "/internal/testutil"
	selfDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); path != root && (strings.HasPrefix(n, ".") || n == "testdata" || n == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if dir, _ := filepath.Abs(filepath.Dir(path)); dir == selfDir {
			return nil // testutil itself
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == self {
				t.Errorf("%s imports %s outside a _test.go file", path, self)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
