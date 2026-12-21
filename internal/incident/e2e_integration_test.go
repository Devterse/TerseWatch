//go:build integration

package incident

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

// TestPipelineWithFakeTelegram wires Manager to the real notify.Telegram
// client against an httptest Bot API: db down → app down (grouped) → AI edit
// → recovery reply.
func TestPipelineWithFakeTelegram(t *testing.T) {
	const token = "42:INTEGRATION-TOKEN"
	srv := testutil.NewTelegramServer(t, token)

	tg := notify.NewTelegram(config.TelegramConfig{APIBase: srv.URL, ChatIDs: []int64{-100}}, token, srv.Client(), nil)
	store := newMemStore()
	ai := &fakeAnalyzer{result: domain.Analysis{Structured: true, Cause: "main-db 다운", Confidence: domain.ConfidenceHigh}}
	m := NewManager(Deps{
		Store: store, Notifiers: []domain.Notifier{tg}, Analyzer: ai, Targets: testTargets(),
		Config:  config.IncidentConfig{ChangeLookback: config.Duration(6 * time.Hour), MetricWindow: config.Duration(10 * time.Minute), SimilarLimit: 3},
		AIDelay: 20 * time.Millisecond, Now: func() time.Time { return t0 },
	})
	defer m.Shutdown(context.Background())

	ctx := context.Background()
	start := time.Now()
	if err := m.Handle(ctx, fire("main-db", "target_down")); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("first alert took %s (> 1s target)", time.Since(start))
	}
	if err := m.Handle(ctx, fire("terselog", "target_down")); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	if err := m.Handle(ctx, resolve("main-db", "target_down", t0.Add(3*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := m.Handle(ctx, resolve("terselog", "target_down", t0.Add(4*time.Minute))); err != nil {
		t.Fatal(err)
	}

	m.Wait()

	calls := srv.Calls()
	var sendIdx, editIdx []int
	for i, c := range calls {
		switch c.Method {
		case "sendMessage":
			sendIdx = append(sendIdx, i)
		case "editMessageText":
			editIdx = append(editIdx, i)
		default:
			t.Fatalf("unexpected call %s", c.Method)
		}
	}
	// First alert + recovery; attach/AI/resolution updates are edits.
	if len(sendIdx) != 2 || sendIdx[0] != 0 || len(editIdx) < 2 {
		t.Fatalf("calls = %+v", calls)
	}
	lastEdit := calls[editIdx[len(editIdx)-1]].Text()
	if !strings.Contains(lastEdit, "🤖 AI 분석") || !strings.Contains(lastEdit, "impact: terselog") || !strings.Contains(lastEdit, "(복구됨, 3분 지속)") {
		t.Errorf("final edited text:\n%s", lastEdit)
	}
	if rec := calls[sendIdx[1]].Text(); !strings.Contains(rec, "✅ 복구 #1") || !strings.Contains(rec, "지속 시간: 4m") {
		t.Errorf("recovery:\n%s", rec)
	}
}
