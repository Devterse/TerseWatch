package incident

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
)

var _ Store = (*memStore)(nil)

// memStore is an in-memory Store for tests.
type memStore struct {
	mu          sync.Mutex
	nextID      int64
	incidents   map[int64]domain.Incident
	contexts    map[int64]domain.IncidentContext
	resolutions map[int64][]domain.Resolution
	changes     []domain.ChangeEvent
	baselines   map[string]domain.Baseline     // "target|metric" or "target|metric|{k=v}"
	labelSets   map[string][]map[string]string // "target|metric" -> SeriesLabels result
	blCalls     []string                       // Baseline calls as "target|metric|{k=v}" ("target|metric|" unlabelled)
	latest      map[string][]domain.Metric
	series      map[string][]domain.MetricPoint
	logs        map[string][]domain.LogEvent
	similar     []domain.SimilarIncident
	createErr   error
	saveCtxN    int
}

func newMemStore() *memStore {
	return &memStore{
		incidents:   map[int64]domain.Incident{},
		contexts:    map[int64]domain.IncidentContext{},
		resolutions: map[int64][]domain.Resolution{},
		baselines:   map[string]domain.Baseline{},
		latest:      map[string][]domain.Metric{},
		series:      map[string][]domain.MetricPoint{},
		logs:        map[string][]domain.LogEvent{},
		labelSets:   map[string][]map[string]string{},
	}
}

func (s *memStore) LatestMetrics(_ context.Context, target string) ([]domain.Metric, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latest[target], nil
}
func (s *memStore) MetricSeries(_ context.Context, target, metric string, _ domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return inRange(s.series[target+"|"+metric], from, to), nil
}

// inRange keeps the points within [from, to] (both inclusive).
func inRange(pts []domain.MetricPoint, from, to time.Time) []domain.MetricPoint {
	var out []domain.MetricPoint
	for _, p := range pts {
		if !p.At.Before(from) && !p.At.After(to) {
			out = append(out, p)
		}
	}
	return out
}
func (s *memStore) RecentLogs(_ context.Context, target string, _ time.Time, _ int) ([]domain.LogEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logs[target], nil
}
func (s *memStore) ChangesBetween(_ context.Context, targets []string, from, to time.Time) ([]domain.ChangeEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.ChangeEvent
	for _, c := range s.changes {
		if slices.Contains(targets, c.Target) && !c.At.Before(from) && !c.At.After(to) {
			out = append(out, c)
		}
	}
	return out, nil
}
func (s *memStore) Baseline(_ context.Context, target, metric string, labels map[string]string, _ time.Time) (domain.Baseline, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := target + "|" + metric
	if lk := notify.FormatLabels(labels); lk != "" {
		k += "|" + lk
	}
	s.blCalls = append(s.blCalls, target+"|"+metric+"|"+notify.FormatLabels(labels))
	b, ok := s.baselines[k]
	if !ok {
		return domain.Baseline{}, domain.ErrNotFound
	}
	return b, nil
}

func (s *memStore) BaselineCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.blCalls)
}
func (s *memStore) CreateIncident(_ context.Context, inc domain.Incident) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.createErr != nil {
		return 0, s.createErr
	}
	s.nextID++
	inc.ID = s.nextID
	s.incidents[inc.ID] = cloneIncident(inc)
	return inc.ID, nil
}
func (s *memStore) UpdateIncident(_ context.Context, inc domain.Incident) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.incidents[inc.ID]; !ok {
		return domain.ErrNotFound
	}
	s.incidents[inc.ID] = cloneIncident(inc)
	return nil
}
func (s *memStore) GetIncident(_ context.Context, id int64) (domain.Incident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inc, ok := s.incidents[id]
	if !ok {
		return domain.Incident{}, domain.ErrNotFound
	}
	return cloneIncident(inc), nil
}
func (s *memStore) OpenIncidents(context.Context) ([]domain.Incident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Incident
	for _, inc := range s.incidents {
		if inc.Status == domain.IncidentOpen {
			out = append(out, cloneIncident(inc))
		}
	}
	return out, nil
}
func (s *memStore) SaveContext(_ context.Context, ic domain.IncidentContext) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.contexts[ic.Incident.ID] = ic
	s.saveCtxN++
	return nil
}
func (s *memStore) LoadContext(_ context.Context, id int64) (domain.IncidentContext, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ic, ok := s.contexts[id]
	if !ok {
		return domain.IncidentContext{}, domain.ErrNotFound
	}
	return ic, nil
}
func (s *memStore) SaveResolution(_ context.Context, r domain.Resolution) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolutions[r.IncidentID] = append([]domain.Resolution{r}, s.resolutions[r.IncidentID]...)
	return nil
}
func (s *memStore) Resolutions(_ context.Context, id int64) ([]domain.Resolution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resolutions[id], nil
}
func (s *memStore) SimilarIncidents(_ context.Context, _ domain.IncidentSignature, _ int64, limit int) ([]domain.SimilarIncident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.similar) > limit {
		return s.similar[:limit], nil
	}
	return s.similar, nil
}

func (s *memStore) incident(id int64) domain.Incident {
	inc, _ := s.GetIncident(context.Background(), id)
	return inc
}

// fakeAnalyzer returns a fixed result or error, optionally blocking.
type fakeAnalyzer struct {
	mu     sync.Mutex
	result domain.Analysis
	err    error
	block  bool
	calls  []domain.IncidentContext
}

func (a *fakeAnalyzer) Analyze(ctx context.Context, ic domain.IncidentContext) (domain.Analysis, error) {
	a.mu.Lock()
	a.calls = append(a.calls, ic)
	block, res, err := a.block, a.result, a.err
	a.mu.Unlock()
	if block {
		<-ctx.Done()
		return domain.Analysis{}, ctx.Err()
	}
	return res, err
}

func (a *fakeAnalyzer) Calls() []domain.IncidentContext {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls)
}

type fakeSnap struct {
	ev    domain.Evidence
	err   error
	sleep time.Duration
}

func (f fakeSnap) Snapshot(ctx context.Context) (domain.Evidence, error) {
	if f.sleep > 0 {
		select {
		case <-ctx.Done():
			return domain.Evidence{}, ctx.Err()
		case <-time.After(f.sleep):
		}
	}
	return f.ev, f.err
}

func (s *memStore) SeriesLabels(_ context.Context, target, metric string) ([]map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.labelSets[target+"|"+metric], nil
}

// MetricSeriesFor serves s.series["target|metric|{k=v}"].
func (s *memStore) MetricSeriesFor(_ context.Context, target, metric string, labels map[string]string, _ domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return inRange(s.series[target+"|"+metric+"|"+notify.FormatLabels(labels)], from, to), nil
}

func (s *memStore) Context(id int64) (domain.IncidentContext, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ic, ok := s.contexts[id]
	return ic, ok
}

func (s *memStore) SaveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveCtxN
}
