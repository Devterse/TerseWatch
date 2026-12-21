package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// maintStore is a fake maintenanceStore recording Rollup/ApplyRetention calls.
type maintStore struct {
	mu           sync.Mutex
	calls        []string
	rollupErrs   map[time.Duration]error // keyed by offset from base
	retentionErr map[time.Duration]error
	base         time.Time
	ret          domain.Retention
}

func (s *maintStore) Rollup(_ context.Context, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	off := now.Sub(s.base)
	s.calls = append(s.calls, fmt.Sprintf("rollup@%v", off))
	return s.rollupErrs[off]
}

func (s *maintStore) ApplyRetention(_ context.Context, now time.Time, r domain.Retention) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	off := now.Sub(s.base)
	s.calls = append(s.calls, fmt.Sprintf("retention@%v", off))
	s.ret = r
	return s.retentionErr[off]
}

func (s *maintStore) log() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.calls, " ")
}

// runTicks drives maintenance with a fake tick source: it sends one tick per
// offset over an unbuffered channel (so tick N+1 is only accepted after tick
// N was fully processed), then cancels and waits for run to return nil.
func runTicks(t *testing.T, m maintenance, store *maintStore, cfg *config.Config, offsets ...time.Duration) (gotInterval time.Duration, stopped bool) {
	t.Helper()
	ticks := make(chan time.Time)
	var (
		mu       sync.Mutex
		interval time.Duration
		stopCall bool
	)
	m.newTicker = func(d time.Duration) (<-chan time.Time, func()) {
		mu.Lock()
		interval = d
		mu.Unlock()
		return ticks, func() { mu.Lock(); stopCall = true; mu.Unlock() }
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.run(ctx, store, cfg, slog.New(slog.DiscardHandler)) }()
	for _, off := range offsets {
		select {
		case ticks <- store.base.Add(off):
		case <-time.After(5 * time.Second):
			t.Fatalf("tick %v not consumed", off)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v, want nil on cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after cancel")
	}
	mu.Lock()
	defer mu.Unlock()
	return interval, stopCall
}

func TestMaintenanceTicks(t *testing.T) {
	cfg := parseConfig(t, "targets:\n  - {name: h, type: host}\n")
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	m := func(retention time.Duration) maintenance {
		return maintenance{rollupEvery: 5 * time.Minute, retentionEvery: retention}
	}
	mins := func(ms ...int) []time.Duration {
		out := make([]time.Duration, len(ms))
		for i, v := range ms {
			out[i] = time.Duration(v) * time.Minute
		}
		return out
	}
	boom := errors.New("boom")

	cases := []struct {
		name         string
		retention    time.Duration
		offsets      []time.Duration
		rollupErrs   map[time.Duration]error
		retentionErr map[time.Duration]error
		want         string
	}{
		{
			name:      "rollup every tick, retention at most once per interval",
			retention: 15 * time.Minute,
			offsets:   mins(0, 5, 10, 15, 20, 25, 30),
			want: "rollup@0s retention@0s rollup@5m0s rollup@10m0s rollup@15m0s retention@15m0s " +
				"rollup@20m0s rollup@25m0s rollup@30m0s retention@30m0s",
		},
		{
			name:       "rollup error skips retention for that tick",
			retention:  15 * time.Minute,
			offsets:    mins(0, 5, 10, 15, 20),
			rollupErrs: map[time.Duration]error{0: boom, 15 * time.Minute: boom},
			want: "rollup@0s rollup@5m0s retention@5m0s rollup@10m0s rollup@15m0s " +
				"rollup@20m0s retention@20m0s",
		},
		{
			name:         "retention error retries on the next successful rollup",
			retention:    time.Hour,
			offsets:      mins(0, 5, 10),
			retentionErr: map[time.Duration]error{0: boom},
			want:         "rollup@0s retention@0s rollup@5m0s retention@5m0s rollup@10m0s",
		},
		{
			name:      "default retention interval is hourly",
			retention: 0,
			offsets:   mins(0, 5, 55, 60, 65),
			want:      "rollup@0s retention@0s rollup@5m0s rollup@55m0s rollup@1h0m0s retention@1h0m0s rollup@1h5m0s",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &maintStore{base: base, rollupErrs: tc.rollupErrs, retentionErr: tc.retentionErr}
			interval, stopped := runTicks(t, m(tc.retention), store, cfg, tc.offsets...)
			if got := store.log(); got != tc.want {
				t.Errorf("calls:\n got  %s\n want %s", got, tc.want)
			}
			if interval != 5*time.Minute {
				t.Errorf("ticker interval = %v, want 5m", interval)
			}
			if !stopped {
				t.Error("ticker not stopped on return")
			}
		})
	}

	t.Run("retention policy from config", func(t *testing.T) {
		store := &maintStore{base: base}
		runTicks(t, m(time.Hour), store, cfg, 0)
		want := domain.Retention{
			Raw:           cfg.Retention.Raw.D(),
			Rollup5m:      cfg.Retention.Rollup5m.D(),
			Rollup1h:      cfg.Retention.Rollup1h.D(),
			Changes:       cfg.Retention.Changes.D(),
			EvidenceBlobs: cfg.Retention.EvidenceBlobs.D(),
		}
		if store.ret != want || want.Raw == 0 {
			t.Errorf("retention = %+v, want %+v", store.ret, want)
		}
	})

	t.Run("zero value uses default rollup interval", func(t *testing.T) {
		store := &maintStore{base: base}
		interval, _ := runTicks(t, maintenance{}, store, cfg)
		if interval != rollupEvery {
			t.Errorf("ticker interval = %v, want %v", interval, rollupEvery)
		}
	})

	t.Run("real ticker with short interval", func(t *testing.T) {
		store := &maintStore{base: time.Time{}}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- maintenance{rollupEvery: time.Millisecond}.run(ctx, store, cfg, slog.New(slog.DiscardHandler))
		}()
		deadline := time.After(5 * time.Second)
		for !strings.Contains(store.log(), "retention@") {
			select {
			case <-deadline:
				cancel()
				t.Fatalf("no retention after real ticks: %s", store.log())
			case <-time.After(time.Millisecond):
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("run = %v", err)
		}
	})
}

// closeCounter builds TargetSets whose Close counts calls per target.
type closeCounter struct {
	mu     sync.Mutex
	counts map[string]int
	order  []string // build order
}

func (c *closeCounter) set(name string) domain.TargetSet {
	c.mu.Lock()
	c.order = append(c.order, name)
	c.mu.Unlock()
	return domain.TargetSet{Target: name, Close: func() error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.counts[name]++
		return nil
	}}
}

func TestConstructorsBuild(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	cfg := parseConfig(t, `
targets:
  - {name: h, type: host}
  - name: web
    type: http
    http: {url: "http://127.0.0.1:1/health"}
  - name: web2
    type: http
    http: {url: "http://127.0.0.1:2/health"}
  - {name: h2, type: host}
`)
	names := []string{"h", "web", "web2", "h2"}

	newCtors := func(cc *closeCounter, failAt string, changeErr error) constructors {
		ctor := func(t config.Target, _ *config.Config, _ func(string) string, _ *slog.Logger) (domain.TargetSet, error) {
			if t.Name == failAt {
				return domain.TargetSet{}, errors.New("ctor failed")
			}
			return cc.set(t.Name), nil
		}
		return constructors{
			byType: map[config.TargetType]targetCtor{config.TypeHost: ctor, config.TypeHTTP: ctor},
			change: func(*config.Config) (domain.TargetSet, error) {
				if changeErr != nil {
					return domain.TargetSet{}, changeErr
				}
				return cc.set(config.ReservedChangeTarget), nil
			},
		}
	}

	t.Run("ok builds change set last", func(t *testing.T) {
		cc := &closeCounter{counts: map[string]int{}}
		sets, err := newCtors(cc, "", nil).build(cfg, noEnv, logger)
		if err != nil {
			t.Fatal(err)
		}
		want := append(append([]string{}, names...), config.ReservedChangeTarget)
		var got []string
		for _, s := range sets {
			got = append(got, s.Target)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") || strings.Join(cc.order, ",") != strings.Join(want, ",") {
			t.Errorf("sets = %v, build order = %v, want %v", got, cc.order, want)
		}
		if len(cc.counts) != 0 {
			t.Errorf("closed on success: %v", cc.counts)
		}
	})

	for n, failing := range names {
		t.Run(fmt.Sprintf("target %d (%s) fails", n+1, failing), func(t *testing.T) {
			cc := &closeCounter{counts: map[string]int{}}
			sets, err := newCtors(cc, failing, nil).build(cfg, noEnv, logger)
			if err == nil || sets != nil {
				t.Fatalf("sets = %v, err = %v; want nil, error", sets, err)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("target %q", failing)) || !strings.Contains(err.Error(), "ctor failed") {
				t.Errorf("err = %v, want it to name target %q", err, failing)
			}
			for _, built := range names[:n] {
				if cc.counts[built] != 1 {
					t.Errorf("Close(%s) called %d times, want 1", built, cc.counts[built])
				}
			}
			if len(cc.counts) != n {
				t.Errorf("closed %v, want exactly %v", cc.counts, names[:n])
			}
			for _, b := range cc.order {
				if b == config.ReservedChangeTarget {
					t.Error("change set built although a target failed")
				}
			}
		})
	}

	t.Run("change source fails closes every target once", func(t *testing.T) {
		cc := &closeCounter{counts: map[string]int{}}
		sets, err := newCtors(cc, "", errors.New("bad watch")).build(cfg, noEnv, logger)
		if err == nil || sets != nil || !strings.Contains(err.Error(), "change sources") || !strings.Contains(err.Error(), "bad watch") {
			t.Fatalf("sets = %v, err = %v", sets, err)
		}
		for _, built := range names {
			if cc.counts[built] != 1 {
				t.Errorf("Close(%s) called %d times, want 1", built, cc.counts[built])
			}
		}
	})

	t.Run("type missing from injected map is unsupported", func(t *testing.T) {
		cc := &closeCounter{counts: map[string]int{}}
		c := newCtors(cc, "", nil)
		delete(c.byType, config.TypeHTTP)
		_, err := c.build(cfg, noEnv, logger)
		if err == nil || !strings.Contains(err.Error(), `target "web": unsupported type "http"`) {
			t.Fatalf("err = %v", err)
		}
		if cc.counts["h"] != 1 || len(cc.counts) != 1 {
			t.Errorf("closed = %v, want only h once", cc.counts)
		}
	})

	t.Run("real constructors cover every config type", func(t *testing.T) {
		ctors := realTargetCtors()
		for _, tt := range []config.TargetType{config.TypeHost, config.TypeHTTP, config.TypeLog, config.TypeMySQL, config.TypeRedis, config.TypeDocker} {
			if ctors[tt] == nil {
				t.Errorf("no real constructor for %q", tt)
			}
		}
	})
}
