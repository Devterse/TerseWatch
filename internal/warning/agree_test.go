package warning

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/stats"
)

// sameSeriesStore serves one series for every window and granularity, so the
// early warning (6h of 5m) and the morning report (7d of 1h) see the same
// points.
type sameSeriesStore struct {
	domain.Store
	metric string
	pts    []domain.MetricPoint
}

func (s *sameSeriesStore) LatestMetrics(context.Context, string) ([]domain.Metric, error) {
	return []domain.Metric{{Name: s.metric, Value: s.pts[len(s.pts)-1].Value}}, nil
}

func (s *sameSeriesStore) SeriesLabels(_ context.Context, _, metric string) ([]map[string]string, error) {
	if metric != s.metric {
		return nil, domain.ErrNotFound
	}
	return []map[string]string{nil}, nil
}

func (s *sameSeriesStore) MetricSeriesFor(_ context.Context, _, metric string, _ map[string]string, _ domain.Granularity, _, _ time.Time) ([]domain.MetricPoint, error) {
	if metric != s.metric {
		return nil, nil
	}
	return s.pts, nil
}

func (s *sameSeriesStore) LastNotified(context.Context, string) (time.Time, error) {
	return time.Time{}, nil
}

func (s *sameSeriesStore) SetLastNotified(context.Context, string, time.Time) error { return nil }

func (s *sameSeriesStore) OpenIncidents(context.Context) ([]domain.Incident, error) {
	return nil, nil
}

// The real-time early warning and the morning report use one forecast model
// (stats.Forecast) and the rule's Within: for the same series and rule they
// both warn with the same ETA, or neither does.
func TestWarningAndReportAgree(t *testing.T) {
	hourly := func(values ...float64) []domain.MetricPoint {
		out := make([]domain.MetricPoint, len(values))
		for i, v := range values {
			at := t0.Add(-time.Duration(len(values)-1-i) * time.Hour)
			out[i] = domain.MetricPoint{At: at, Value: v, Min: v, Max: v, Count: 1}
		}
		return out
	}
	rising := hourly(80, 81, 82, 83, 84, 85, 86)  // reaches 95 in 9h
	falling := hourly(70, 66, 62, 58, 54, 50, 46) // reaches 10 in 9h
	noisy := hourly(80, 81.6, 81.7, 83.4, 83.8, 85.3, 85.5)
	tests := []struct {
		name   string
		op     string
		limit  float64
		within time.Duration
		pts    []domain.MetricPoint
		warn   bool
	}{
		{"rising within", ">", 95, 12 * time.Hour, rising, true},
		{"rising beyond within", ">", 95, 6 * time.Hour, rising, false},
		{"falling within", "<", 10, 12 * time.Hour, falling, true},
		{"falling beyond within", "<=", 10, 6 * time.Hour, falling, false},
		{"wrong direction", "<", 10, 48 * time.Hour, rising, false},
		{"noisy uses the fitted line", ">=", 95, 24 * time.Hour, noisy, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := config.Rule{Name: "r", Target: "app", Metric: "pool.used", Op: tc.op, Value: tc.limit, Kind: config.RuleKindTrend, Within: config.Duration(tc.within)}
			st := &sameSeriesStore{metric: r.Metric, pts: tc.pts}
			note := &fakeNotifier{}
			New(Deps{Store: st, Notifier: note, Rules: []config.Rule{r}, Now: func() time.Time { return t0 }}).Check(context.Background())
			report, err := notify.BuildReport(context.Background(), st, []config.Target{{Name: "app", Type: config.TypeHTTP}}, []config.Rule{r}, t0)
			if err != nil {
				t.Fatal(err)
			}

			sent := note.sent()
			reportWarns := strings.Contains(report, "도달 예상")
			if (len(sent) == 1) != tc.warn || reportWarns != tc.warn {
				t.Fatalf("warning sent %d, report warns %v, want %v\nreport:\n%s", len(sent), reportWarns, tc.warn, report)
			}
			if !tc.warn {
				return
			}
			eta, ok := stats.Forecast(tc.pts, tc.limit, tc.op != "<" && tc.op != "<=")
			if !ok {
				t.Fatal("forecast not ok")
			}
			want := notify.FormatETA(eta) + " " + notify.FormatValue(tc.limit, "") + " 도달 예상"
			if !strings.Contains(sent[0].Text, want) || !strings.Contains(report, want) {
				t.Errorf("ETA text %q differs:\nwarning: %s\nreport:\n%s", want, sent[0].Text, report)
			}
		})
	}
}
