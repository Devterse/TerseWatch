package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
)

const getMeToken = "123:secret-token"

func TestGetMe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+getMeToken+"/getMe" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{"id":99,"is_bot":true,"first_name":"tw","username":"TerseWatchBot"}}`)
	}))
	defer srv.Close()
	tg := NewTelegram(config.TelegramConfig{APIBase: srv.URL}, getMeToken, srv.Client(), nil)
	me, err := tg.GetMe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if me.ID != 99 || me.Username != "TerseWatchBot" {
		t.Errorf("GetMe = %+v", me)
	}
}

func TestGetMeErrorHidesToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
	}))
	defer srv.Close()
	tg := NewTelegram(config.TelegramConfig{APIBase: srv.URL}, getMeToken, srv.Client(), nil)
	_, err := tg.GetMe(context.Background())
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("token leaked: %v", err)
	}

	// Transport error: the URL (with the token) must not appear either.
	srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = tg.GetMe(ctx)
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("transport error = %v", err)
	}
}

func TestGetUpdatesParsesChannelOrigin(t *testing.T) {
	f := newFakeTG(t)
	f.QueueUpdates(`[
		{"update_id":1,"message":{"message_id":1,"text":"/mute 7d","chat":{"id":-100},"from":{"id":777000,"is_bot":false},"sender_chat":{"id":-1009,"type":"channel"},"is_automatic_forward":true}},
		{"update_id":2,"message":{"message_id":2,"text":"/mute 7d","chat":{"id":-100},"from":{"id":1087968824,"is_bot":true},"sender_chat":{"id":-100,"type":"supergroup"}}},
		{"update_id":3,"message":{"message_id":3,"text":"/status","chat":{"id":-100},"from":{"id":4242,"is_bot":false}}}]`)
	tg := newTG(f)
	ups, err := tg.GetUpdates(context.Background(), 0, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ups) != 3 {
		t.Fatalf("updates = %+v", ups)
	}
	if !ups[0].SenderChat || !ups[0].AutoForward || ups[0].UserID != 777000 {
		t.Errorf("auto-forward = %+v", ups[0])
	}
	if !ups[1].SenderChat || ups[1].AutoForward {
		t.Errorf("anonymous admin = %+v", ups[1])
	}
	if ups[2].SenderChat || ups[2].AutoForward {
		t.Errorf("plain message = %+v", ups[2])
	}
}
