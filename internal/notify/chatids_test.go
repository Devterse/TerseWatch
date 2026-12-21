package notify

import (
	"slices"
	"testing"

	"github.com/Devterse/TerseWatch/internal/config"
)

// ChatIDs returns the configured chats as a copy (callers cannot change them).
func TestTelegramChatIDsIsCopy(t *testing.T) {
	tg := NewTelegram(config.TelegramConfig{APIBase: "http://127.0.0.1:1", ChatIDs: []int64{-1, -2}}, "x", nil, nil)
	ids := tg.ChatIDs()
	ids[0] = 99
	if got := tg.ChatIDs(); !slices.Equal(got, []int64{-1, -2}) {
		t.Fatalf("ChatIDs = %v, want a copy of [-1 -2]", got)
	}
}
