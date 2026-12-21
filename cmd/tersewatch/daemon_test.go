package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/incident"
	"github.com/Devterse/TerseWatch/internal/rule"
	"github.com/Devterse/TerseWatch/internal/storage"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

func openStore(t *testing.T) *storage.SQLite {
	t.Helper()
	s, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "tw.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func parseConfig(t *testing.T, y string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(y))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	return cfg
}

func TestBuildTargetSets(t *testing.T) {
	dir := t.TempDir()
	logs := &syncBuffer{}
	logger := newLogger(logs, "debug")

	t.Run("ok", func(t *testing.T) {
		cfg := parseConfig(t, `
targets:
  - {name: h, type: host}
  - name: web
    type: http
    http: {url: "http://127.0.0.1:1/health"}
change:
  deploy_marker_file: `+filepath.Join(dir, "m.jsonl")+`
`)
		sets, err := buildTargetSets(cfg, noEnv, logger)
		if err != nil {
			t.Fatal(err)
		}
		defer closeSets(sets, logger)
		if len(sets) != 3 || sets[0].Target != "h" || sets[1].Target != "web" || sets[2].Target != config.ReservedChangeTarget {
			names := []string{}
			for _, s := range sets {
				names = append(names, s.Target)
			}
			t.Fatalf("sets = %v", names)
		}
	})

	t.Run("mysql dsn env empty", func(t *testing.T) {
		cfg := parseConfig(t, `
targets:
  - {name: h, type: host}
  - name: web
    type: http
    http: {url: "http://127.0.0.1:1/health"}
  - name: main-db
    type: mysql
    mysql: {dsn_env: TW_TEST_EMPTY_DSN}
`)
		sets, err := buildTargetSets(cfg, noEnv, logger)
		if err == nil || sets != nil {
			t.Fatalf("sets = %v, err = %v; want nil, error", sets, err)
		}
		if !strings.Contains(err.Error(), `target "main-db"`) || !strings.Contains(err.Error(), "TW_TEST_EMPTY_DSN") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("mysql dsn never leaks", func(t *testing.T) {
		cfg := parseConfig(t, `
targets:
  - name: main-db
    type: mysql
    mysql: {dsn_env: TW_DSN}
`)
		const secret = "user:hunter2@tcp(db:3306)/?bogus%zz"
		_, err := buildTargetSets(cfg, func(k string) string {
			if k == "TW_DSN" {
				return secret
			}
			return ""
		}, logger)
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("DSN leaked into error: %v", err)
		}
		if strings.Contains(logs.String(), "hunter2") {
			t.Fatal("DSN leaked into logs")
		}
	})

	t.Run("unsupported type after built sets", func(t *testing.T) {
		// Bypasses config validation to reach the default branch.
		cfg := parseConfig(t, "targets:\n  - {name: h, type: host}\n")
		cfg.Targets = append(cfg.Targets, config.Target{Name: "x", Type: "bogus"})
		sets, err := buildTargetSets(cfg, noEnv, logger)
		if err == nil || sets != nil || !strings.Contains(err.Error(), `unsupported type "bogus"`) {
			t.Fatalf("sets = %v, err = %v", sets, err)
		}
	})

	t.Run("change source error", func(t *testing.T) {
		cfg := parseConfig(t, "targets:\n  - {name: h, type: host}\n")
		cfg.Change.WatchFiles = []config.WatchedFile{{Target: "h"}} // path missing
		sets, err := buildTargetSets(cfg, noEnv, logger)
		if err == nil || sets != nil || !strings.Contains(err.Error(), "change sources") {
			t.Fatalf("sets = %v, err = %v", sets, err)
		}
	})
}

func TestCloseSets(t *testing.T) {
	logs := &syncBuffer{}
	logger := newLogger(logs, "warn")
	var closed []string
	mk := func(name string, err error) domain.TargetSet {
		return domain.TargetSet{Target: name, Close: func() error { closed = append(closed, name); return err }}
	}
	closeSets([]domain.TargetSet{
		mk("a", nil),
		{Target: "no-close"},
		mk("b", errors.New("close failed")),
		mk("c", nil),
	}, logger)
	if strings.Join(closed, ",") != "a,b,c" {
		t.Errorf("closed = %v, want every set closed despite an error", closed)
	}
	if out := logs.String(); !strings.Contains(out, "close target") || !strings.Contains(out, `"target":"b"`) {
		t.Errorf("close error not logged: %s", out)
	}
	closeSets(nil, logger) // no-op
}

// TestRunMaintenanceStopsOnCancel covers what is reachable without a seam:
// runMaintenance builds the retention policy and returns nil once ctx is
// done. The tick branches (rollup, then retention at most hourly, skipping
// retention when rollup fails) need an injectable ticker/interval in
// daemon.go; see the worker report.
func TestRunMaintenanceStopsOnCancel(t *testing.T) {
	store := openStore(t)
	cfg := parseConfig(t, "targets:\n  - {name: h, type: host}\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- runMaintenance(ctx, store, cfg, newLogger(&syncBuffer{}, "error")) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runMaintenance = %v, want nil on cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runMaintenance did not return after cancel")
	}
}

func TestSendReport(t *testing.T) {
	store := openStore(t)
	cfg := parseConfig(t, `
targets:
  - {name: h, type: host}
report: {enabled: true, at: "08:30", timezone: Asia/Seoul}
`)
	logger := newLogger(&syncBuffer{}, "debug")

	t.Run("sends a report", func(t *testing.T) {
		n := testutil.NewNotifier("fake")
		loc, err := reportLocation(cfg.Report.Timezone)
		if err != nil {
			t.Fatal(err)
		}
		sendReport(context.Background(), store, n, cfg.Targets, nil, time.Now().In(loc), logger)
		sent := n.Sends()
		if len(sent) != 1 || sent[0].Kind != domain.MsgReport || strings.TrimSpace(sent[0].Text) == "" {
			t.Fatalf("sent = %+v", sent)
		}
		// The zoned time is used as given: the header shows the report zone.
		if !strings.Contains(sent[0].Text, "KST") {
			t.Errorf("report header not in Asia/Seoul: %q", sent[0].Text)
		}
	})

	t.Run("send failure is logged, not fatal", func(t *testing.T) {
		logs := &syncBuffer{}
		n := testutil.NewNotifier("fake")
		n.SetSendErr(errors.New("telegram 502"))
		sendReport(context.Background(), store, n, cfg.Targets, nil, time.Now(), newLogger(logs, "warn"))
		if !strings.Contains(logs.String(), "send health report") || !strings.Contains(logs.String(), "telegram 502") {
			t.Errorf("logs = %s", logs.String())
		}
	})

	t.Run("build failure skips sending", func(t *testing.T) {
		logs := &syncBuffer{}
		n := testutil.NewNotifier("fake")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sendReport(ctx, store, n, cfg.Targets, nil, time.Now(), newLogger(logs, "warn"))
		if len(n.Sends()) != 0 {
			t.Errorf("sent %d messages after build failure", len(n.Sends()))
		}
		if !strings.Contains(logs.String(), "build health report") {
			t.Errorf("logs = %s", logs.String())
		}
	})
}

// TestSinkIsolatesStoreFailure: a failing store must not stop status
// tracking or rule evaluation/alerting.
func TestSinkIsolatesStoreFailure(t *testing.T) {
	store := openStore(t)
	cfg := parseConfig(t, `
targets:
  - {name: h, type: host}
rules:
  - {name: cpu_high, target: h, metric: cpu.percent, op: ">", value: 90, for: 0s}
`)
	n := testutil.NewNotifier("fake")
	logs := &syncBuffer{}
	logger := newLogger(logs, "debug")
	engine := rule.NewEngine(cfg.Rules, time.Now)
	manager := incident.NewManager(incident.Deps{
		Store:     store,
		Notifiers: []domain.Notifier{n},
		Targets:   cfg.Targets,
		Config:    cfg.Incident,
		Now:       time.Now,
		Logger:    logger,
	})
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = manager.Shutdown(ctx)
	}()
	status := newStatusTracker(cfg.Targets)
	sink := newSink(store, engine, manager, status, logger)

	if err := store.Close(); err != nil { // every SaveResult now fails
		t.Fatal(err)
	}
	now := time.Now()
	up := true
	sink(context.Background(), domain.CollectResult{Target: "h", At: now, Up: &up, Metrics: []domain.Metric{
		{Target: "h", Name: "cpu.percent", Value: 99, At: now},
	}})

	if !strings.Contains(logs.String(), "save result") {
		t.Errorf("store failure not logged: %s", logs.String())
	}
	st := status.snapshot()
	if len(st) != 1 || st[0].Up == nil || !*st[0].Up || len(st[0].Metrics) != 1 {
		t.Errorf("status not updated: %+v", st)
	}
	if len(engine.ActiveAlerts()) != 1 {
		t.Errorf("active alerts = %+v, want cpu_high firing", engine.ActiveAlerts())
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(n.Sends()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(n.Sends()) == 0 {
		t.Errorf("no alert sent while the store was failing; logs:\n%s", logs.String())
	}
}

func TestStatusSource(t *testing.T) {
	cfg := parseConfig(t, "targets:\n  - {name: h, type: host}\n")
	engine := rule.NewEngine(cfg.Rules, time.Now)
	manager := incident.NewManager(incident.Deps{Store: openStore(t), Targets: cfg.Targets, Config: cfg.Incident, Now: time.Now,
		Logger: newLogger(&syncBuffer{}, "error")})
	src := newStatusTracker(cfg.Targets).source(engine, manager)

	st, err := src(context.Background())
	if err != nil || len(st.Targets) != 1 || st.Targets[0].Name != "h" || len(st.Active) != 0 || len(st.Open) != 0 {
		t.Fatalf("status = %+v, %v", st, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := src(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ctx: err = %v", err)
	}
}

func TestStatusTrackerHeadlineCap(t *testing.T) {
	s := newStatusTracker([]config.Target{{Name: "h", Type: config.TypeHost}})
	now := time.Now()
	var ms []domain.Metric
	for i := 0; i < maxHeadlineMetrics+3; i++ {
		ms = append(ms, domain.Metric{Name: "disk.used_percent", Labels: map[string]string{"path": string(rune('a' + i))}, Value: float64(i), At: now})
	}
	ms = append(ms, domain.Metric{Name: "cpu.percent", Value: 1, At: now.Add(time.Second)})
	s.observe(domain.CollectResult{Target: "h", At: now, Metrics: ms})
	st := s.snapshot()
	if len(st) != 1 || len(st[0].Metrics) != maxHeadlineMetrics {
		t.Fatalf("metrics = %d, want cap %d", len(st[0].Metrics), maxHeadlineMetrics)
	}
	if st[0].Metrics[0].Name != "cpu.percent" || st[0].Metrics[1].Labels["path"] != "a" {
		t.Errorf("order = %+v", st[0].Metrics[:2])
	}
	if !st[0].LastSeen.Equal(now.Add(time.Second)) || st[0].Up != nil {
		t.Errorf("lastSeen/up = %v/%v", st[0].LastSeen, st[0].Up)
	}
}

func TestReportLocation(t *testing.T) {
	if loc, err := reportLocation(""); err != nil || loc != time.Local {
		t.Errorf(`reportLocation("") = %v, %v; want Local`, loc, err)
	}
	if loc, err := reportLocation("Asia/Seoul"); err != nil || loc.String() != "Asia/Seoul" {
		t.Errorf("reportLocation(Asia/Seoul) = %v, %v", loc, err)
	}
	_, err := reportLocation("Not/AZone")
	if err == nil || !strings.Contains(err.Error(), `report timezone "Not/AZone"`) {
		t.Errorf("reportLocation(Not/AZone) err = %v", err)
	}
}
