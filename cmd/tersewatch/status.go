package main

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/bot"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/incident"
	"github.com/Devterse/TerseWatch/internal/rule"
)

// maxHeadlineMetrics bounds per-target metrics kept for /status (memory budget).
const maxHeadlineMetrics = 6

// headline metric names shown first in /status when present.
var headlinePriority = map[string]int{
	"cpu.percent": 1, "mem.used_percent": 2, "disk.used_percent": 3,
	"http.latency_ms": 1, "hikaricp.connections.pending": 2,
	"mysql.threads_running": 1, "mysql.connections_usage_percent": 2,
	"redis.memory_usage_percent": 1, "redis.connected_clients": 2,
	domain.MetricLogErrors: 1,
}

type targetState struct {
	typ      string
	up       *bool
	lastSeen time.Time
	metrics  map[string]domain.Metric // key: name + labels
}

// statusTracker keeps the latest per-target state for /status.
type statusTracker struct {
	mu      sync.Mutex
	order   []string
	targets map[string]*targetState
}

func newStatusTracker(targets []config.Target) *statusTracker {
	s := &statusTracker{targets: map[string]*targetState{}}
	for _, t := range targets {
		s.order = append(s.order, t.Name)
		s.targets[t.Name] = &targetState{typ: string(t.Type), metrics: map[string]domain.Metric{}}
	}
	return s
}

func metricKey(m domain.Metric) string {
	if len(m.Labels) == 0 {
		return m.Name
	}
	keys := make([]string, 0, len(m.Labels))
	for k := range m.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	k := m.Name
	for _, l := range keys {
		k += "|" + l + "=" + m.Labels[l]
	}
	return k
}

func (s *statusTracker) observe(r domain.CollectResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.targets[r.Target]; ok {
		if r.Up != nil {
			v := *r.Up
			st.up = &v
		}
		if r.Up == nil || *r.Up {
			st.lastSeen = r.At
		}
	}
	for _, m := range r.Metrics {
		tgt := m.Target
		if tgt == "" {
			tgt = r.Target
		}
		st, ok := s.targets[tgt]
		if !ok {
			continue // e.g. unmapped container or the "change" pseudo-target
		}
		if _, isHeadline := headlinePriority[m.Name]; !isHeadline {
			continue
		}
		st.metrics[metricKey(m)] = m
		if !m.At.IsZero() && m.At.After(st.lastSeen) {
			st.lastSeen = m.At
		}
	}
}

func (s *statusTracker) snapshot() []bot.TargetStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]bot.TargetStatus, 0, len(s.order))
	for _, name := range s.order {
		st := s.targets[name]
		ms := make([]domain.Metric, 0, len(st.metrics))
		for _, m := range st.metrics {
			ms = append(ms, m)
		}
		sort.Slice(ms, func(i, j int) bool {
			pi, pj := headlinePriority[ms[i].Name], headlinePriority[ms[j].Name]
			if pi != pj {
				return pi < pj
			}
			return metricKey(ms[i]) < metricKey(ms[j])
		})
		if len(ms) > maxHeadlineMetrics {
			ms = ms[:maxHeadlineMetrics]
		}
		var up *bool
		if st.up != nil {
			v := *st.up
			up = &v
		}
		out = append(out, bot.TargetStatus{Name: name, Type: st.typ, Up: up, LastSeen: st.lastSeen, Metrics: ms})
	}
	return out
}

func (s *statusTracker) source(engine *rule.Engine, manager *incident.Manager) bot.StatusSource {
	return func(ctx context.Context) (bot.Status, error) {
		if err := ctx.Err(); err != nil {
			return bot.Status{}, err
		}
		return bot.Status{
			Active:  engine.ActiveAlerts(),
			Open:    manager.OpenIncidents(),
			Targets: s.snapshot(),
		}, nil
	}
}
