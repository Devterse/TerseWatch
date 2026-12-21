package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestSaveResultBoundsLogs(t *testing.T) {
	s := openTest(t)
	var logs []domain.LogEvent
	for i := 0; i < maxLogsPerResult+50; i++ {
		logs = append(logs, domain.LogEvent{At: t0.Add(time.Duration(i) * time.Millisecond), Message: fmt.Sprint(i)})
	}
	save(t, s, domain.CollectResult{Target: "app", At: t0, Logs: logs})
	got, err := s.RecentLogs(context.Background(), "app", t0.Add(-time.Hour), 1000)
	if err != nil || len(got) != maxLogsPerResult {
		t.Fatalf("kept %d logs, want %d (%v)", len(got), maxLogsPerResult, err)
	}
	if got[0].Message != fmt.Sprint(maxLogsPerResult+49) {
		t.Errorf("newest kept = %q", got[0].Message)
	}
}

func TestSaveResultTruncatesLogMessages(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	ascii := strings.Repeat("a", maxLogMessageBytes+10)
	korean := strings.Repeat("가", maxLogMessageBytes) // 3 bytes per rune
	save(t, s, domain.CollectResult{Target: "app", At: t0, Logs: []domain.LogEvent{
		{Level: "ERROR", Template: ascii, Message: korean},
		{At: t0.Add(time.Second), Level: "ERROR", Template: "short", Message: "short"},
	}})
	logs, err := s.RecentLogs(ctx, "app", t0, 10)
	if err != nil || len(logs) != 2 {
		t.Fatalf("logs = %d, %v", len(logs), err)
	}
	if logs[0].Message != "short" || logs[0].Template != "short" {
		t.Errorf("short log changed: %+v", logs[0])
	}
	long := logs[1]
	if len(long.Template) != maxLogMessageBytes {
		t.Errorf("template len = %d, want %d", len(long.Template), maxLogMessageBytes)
	}
	if len(long.Message) > maxLogMessageBytes || len(long.Message) < maxLogMessageBytes-3 || !utf8.ValidString(long.Message) {
		t.Errorf("message len = %d valid=%v", len(long.Message), utf8.ValidString(long.Message))
	}
	if want := strings.Repeat("가", maxLogMessageBytes/3); long.Message != want {
		t.Errorf("message cut at %d bytes, want %d", len(long.Message), len(want))
	}
}

func TestRecentLogsLimits(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	var logs []domain.LogEvent
	for i := 0; i < defaultRecentLogsLimit+20; i++ {
		logs = append(logs, domain.LogEvent{At: t0, Message: fmt.Sprint(i)}) // same timestamp: id breaks ties
	}
	save(t, s, domain.CollectResult{Target: "app", At: t0, Logs: logs})
	save(t, s, domain.CollectResult{Target: "other", At: t0, Logs: []domain.LogEvent{{Message: "o"}}})

	got, err := s.RecentLogs(ctx, "app", t0, -1)
	if err != nil || len(got) != defaultRecentLogsLimit {
		t.Fatalf("default limit: %d, %v", len(got), err)
	}
	if got[0].Message != fmt.Sprint(defaultRecentLogsLimit+19) {
		t.Errorf("newest first broken: %q", got[0].Message)
	}
	if got, _ := s.RecentLogs(ctx, "app", t0, 3); len(got) != 3 || got[2].Message != fmt.Sprint(defaultRecentLogsLimit+17) {
		t.Errorf("limit 3 = %+v", got)
	}
	if got, _ := s.RecentLogs(ctx, "", t0, 1000); len(got) != defaultRecentLogsLimit+21 {
		t.Errorf("all targets = %d", len(got))
	}
	if got, _ := s.RecentLogs(ctx, "app", t0.Add(time.Millisecond), 10); len(got) != 0 {
		t.Errorf("since after all = %d", len(got))
	}
}

// ---------------------------------------------------------------------------
// MetricSeries label merging
// ---------------------------------------------------------------------------
