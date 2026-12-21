package incident_test

// Regression for verification C defect 1 (RootThenImpact), driven through
// the real SQLite store and notify.Telegram against an httptest Bot API.

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/incident"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/storage"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

const fakeToken = "123456:TEST-BOT-TOKEN"

// The real store satisfies the narrow interface the Manager declares.
var _ incident.Store = (*storage.SQLite)(nil)

// fixedBaselineStore returns fixed numbers for http.p95.
type fixedBaselineStore struct{ *storage.SQLite }

func (b fixedBaselineStore) Baseline(_ context.Context, target, metric string, labels map[string]string, _ time.Time) (domain.Baseline, error) {
	if metric == "http.p95" {
		lw, r := 0.2, 0.25
		return domain.Baseline{Target: target, Metric: metric, Labels: labels, Current: 1.8, LastWeek: &lw, Rolling24h: &r, Unit: "s"}, nil
	}
	return domain.Baseline{}, domain.ErrNotFound
}

type staticSnap []domain.EvidenceItem

func (s staticSnap) Snapshot(context.Context) (domain.Evidence, error) {
	return domain.Evidence{Items: s}, nil
}

type recordingAI struct {
	mu   sync.Mutex
	seen []domain.IncidentContext
}

func (a *recordingAI) Analyze(_ context.Context, ic domain.IncidentContext) (domain.Analysis, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, ic)
	return domain.Analysis{Structured: true, Cause: "main-db 락 경합", Confidence: domain.ConfidenceHigh,
		Citations: []domain.Citation{{EvidenceID: "E1", Claim: "x"}}}, nil
}

func sqliteFire(target, rule, metric string, v float64) domain.AlertEvent {
	now := time.Now()
	return domain.AlertEvent{State: domain.AlertFiring, Rule: rule, Target: target, Signal: "threshold", Metric: metric,
		Value: v, Threshold: 1, Op: ">", Severity: domain.SeverityCritical, Since: now.Add(-time.Minute), At: now}
}

func TestRootThenImpactSQLiteTelegram(t *testing.T) {
	ctx := context.Background()
	f := testutil.NewTelegramServer(t, fakeToken, testutil.WithFirstMessageID(101))
	st, err := storage.Open(ctx, filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now()
	if err := st.SaveResult(ctx, domain.CollectResult{Target: "terselog", Tier: domain.TierMetrics, At: now, Changes: []domain.ChangeEvent{{
		Target: "terselog", Kind: domain.ChangeImageChange, At: now.Add(-2*time.Hour - time.Minute),
		Detail: map[string]string{"old_image": "repo/terselog:v1.4.1", "new_image": "repo/terselog:v1.4.2"},
	}}}); err != nil {
		t.Fatal(err)
	}

	tg := notify.NewTelegram(config.TelegramConfig{APIBase: f.URL, ChatIDs: []int64{-100}}, fakeToken, f.Client(), nil)
	ai := &recordingAI{}
	m := incident.NewManager(incident.Deps{
		Store: fixedBaselineStore{st}, Notifiers: []domain.Notifier{tg}, Analyzer: ai,
		Snapshotters: map[string]domain.Snapshotter{"main-db": staticSnap{{Kind: domain.EvidenceLock, Summary: "lock wait trx 1 on orders"}}},
		Targets: []config.Target{
			{Name: "main-db", Type: "mysql"},
			{Name: "terselog", Type: "http", DependsOn: []string{"main-db"}},
		},
		Config:         config.IncidentConfig{ChangeLookback: config.Duration(6 * time.Hour), MetricWindow: config.Duration(10 * time.Minute), SimilarLimit: 3},
		AIDelay:        50 * time.Millisecond,
		AttachCoalesce: 20 * time.Millisecond,
	})
	defer m.Shutdown(ctx)

	if err := m.Handle(ctx, sqliteFire("main-db", "db_threads", "threads_running", 80)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := m.Handle(ctx, sqliteFire("terselog", "http_p95", "http.p95", 1.8)); err != nil {
		t.Fatal(err)
	}
	m.Wait()

	var sends int
	var last string
	for _, c := range f.Calls() {
		switch c.Method {
		case "sendMessage":
			sends++
		case "editMessageText":
			if c.MessageID != 101 {
				t.Errorf("edit on other message %d", c.MessageID)
			}
			last = c.Text()
		}
	}
	if sends != 1 {
		t.Errorf("sends = %d, want 1", sends)
	}
	for _, want := range []string{"root cause: main-db / impact: terselog", "2h 전 terselog 이미지 v1.4.1→v1.4.2", "p95 1.8s, 평소 0.2s", "🤖 AI 분석"} {
		if !strings.Contains(last, want) {
			t.Errorf("final message missing %q:\n%s", want, last)
		}
	}
	ic, err := st.LoadContext(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ic.Changes) != 1 || len(ic.Baselines) != 1 {
		t.Errorf("stored context changes=%d baselines=%d", len(ic.Changes), len(ic.Baselines))
	}
	ai.mu.Lock()
	defer ai.mu.Unlock()
	if n := len(ai.seen); n == 0 || len(ai.seen[n-1].Changes) != 1 || len(ai.seen[n-1].Incident.Impacted) != 1 {
		t.Errorf("AI never saw terselog's context (%d analyses)", n)
	}
}
