package notify_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/storage"
)

// *storage.SQLite must keep satisfying the narrow store the report reads.
var _ notify.ReportStore = (*storage.SQLite)(nil)

// Defect B2 end to end with the real SQLite store (repro from verification
// report B): / flat at 10%, /data 80% -> 90% over 48h must be warned.
func TestBuildReportDiskPerPathSQLite(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, filepath.Join(t.TempDir(), "tw.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 16, 7, 0, 30, 0, time.UTC)
	start := now.Add(-48 * time.Hour)
	for ts := start; !ts.After(now); ts = ts.Add(5 * time.Minute) {
		f := ts.Sub(start).Hours() / 48
		if err := s.SaveResult(ctx, domain.CollectResult{Target: "web", At: ts, Metrics: []domain.Metric{
			{Target: "web", Name: "disk.used_percent", Value: 10, At: ts, Unit: "%", Labels: map[string]string{"path": "/"}},
			{Target: "web", Name: "disk.used_percent", Value: 80 + 10*f, At: ts, Unit: "%", Labels: map[string]string{"path": "/data"}},
			{Target: "web", Name: "mem.used_percent", Value: 40, At: ts, Unit: "%"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Rollup(ctx, now); err != nil {
		t.Fatal(err)
	}
	txt, err := notify.BuildReport(ctx, s, []config.Target{{Name: "web", Type: config.TypeHost}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, "web[/data] 디스크 사용률") || !strings.Contains(txt, "도달 예상") {
		t.Errorf("/data exhaustion (~2 days away) not warned per path:\n%s", txt)
	}
	if !strings.Contains(txt, "web[/] 디스크 사용률 10%") || !strings.Contains(txt, "web 메모리 40%") {
		t.Errorf("per-series lines missing:\n%s", txt)
	}
}
