//go:build integration

package faultinjection

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/ai"
	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/collector/change"
	httpcollector "github.com/Devterse/TerseWatch/internal/collector/http"
	"github.com/Devterse/TerseWatch/internal/collector/mysql"
	"github.com/Devterse/TerseWatch/internal/collector/redis"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/incident"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/rule"
	"github.com/Devterse/TerseWatch/internal/storage"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

const (
	tgToken    = "4242:FAULT-INJECTION-TOKEN"
	tgTokenEnv = "FI_TELEGRAM_TOKEN"
	alertChat  = -100777

	// unrelatedTarget is a healthy HTTP target present in every scenario,
	// with its own down rule: no message may ever mention it.
	unrelatedTarget = "unrelated-api"

	// Bounded waits. Firing needs interval + `for` + collect timeout
	// (a few seconds with the scenario settings); the margin absorbs slow
	// CI hosts and container restarts.
	waitFire    = 90 * time.Second
	waitRecover = 90 * time.Second
	pollEvery   = 250 * time.Millisecond
)

// commonConfig is prepended to every scenario: fast collection tiers, a
// fake Telegram API, AI disabled (the key env var is never set) and the
// unrelated target is added after it. %[1]s = data dir, %[2]s = fake
// Telegram base URL.
const commonConfig = `
data_dir: %[1]s
intervals:
  liveness: 1s
  metrics: 1s
  heavy: 30s
  stream: 500ms
  timeout: 2s
incident:
  change_lookback: 1h
  metric_window: 10s
telegram:
  token_env: ` + tgTokenEnv + `
  chat_ids: [-100777]
  api_base: %[2]s
ai:
  api_key_env: FI_AI_KEY_NEVER_SET
  delay: 1s
`

// scenario is the scenario-specific part of the config. Targets and Rules
// are YAML list items (each starting with "  - "); Change is an optional
// top-level "change:" block. Env supplies the env vars the targets name
// (DSNs, Redis credentials).
type scenario struct {
	Targets string
	Rules   string
	Change  string
	Env     map[string]string
}

// pipeline is a running in-process TerseWatch: real collectors, SQLite on a
// temp dir, rule engine, incident manager and notify.Telegram talking to a
// fake Bot API. It is stopped by t.Cleanup.
type pipeline struct {
	cfg   *config.Config
	store *storage.SQLite
	tg    *testutil.TelegramServer
}

// startPipeline builds and starts the pipeline for sc.
func startPipeline(t *testing.T, sc scenario) *pipeline {
	t.Helper()
	tg := testutil.NewTelegramServer(t, tgToken)
	unrelated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(unrelated.Close)

	yml := fmt.Sprintf(commonConfig, t.TempDir(), tg.URL) +
		"targets:\n" +
		"  - name: " + unrelatedTarget + "\n    type: http\n    http:\n      url: " + unrelated.URL + "\n" +
		sc.Targets +
		"rules:\n" +
		"  - name: unrelated_down\n    target: " + unrelatedTarget + "\n    metric: up\n    op: \"==\"\n    value: 0\n    for: 2s\n" +
		sc.Rules +
		sc.Change
	cfg, err := config.Parse([]byte(yml))
	if err != nil {
		t.Fatalf("config: %v\n%s", err, yml)
	}
	env := map[string]string{tgTokenEnv: tgToken}
	for k, v := range sc.Env {
		env[k] = v
	}
	getenv := func(k string) string { return env[k] }

	logger, stopLog := testLogger(t)
	ctx, cancel := context.WithCancel(context.Background())

	store, err := storage.Open(ctx, filepath.Join(cfg.DataDir, "tersewatch.db"), logger)
	if err != nil {
		cancel()
		t.Fatalf("open storage: %v", err)
	}
	sets, err := buildSets(cfg, getenv, logger)
	if err != nil {
		cancel()
		_ = store.Close()
		t.Fatalf("build collectors: %v", err)
	}
	telegram := notify.NewTelegram(cfg.Telegram, getenv(cfg.Telegram.TokenEnv), tg.Client(), logger)
	analyzer, err := ai.NewAnalyzer(cfg.AI, getenv(cfg.AI.APIKeyEnv), ai.WithLogger(logger))
	if err != nil {
		cancel()
		t.Fatalf("analyzer: %v", err)
	}
	snaps := map[string]domain.Snapshotter{}
	for _, s := range sets {
		if s.Snapshotter != nil {
			snaps[s.Target] = s.Snapshotter
		}
	}
	engine := rule.NewEngine(cfg.Rules, time.Now)
	manager := incident.NewManager(incident.Deps{
		Store:        store,
		Notifiers:    []domain.Notifier{telegram},
		Analyzer:     analyzer,
		Snapshotters: snaps,
		Targets:      cfg.Targets,
		Config:       cfg.Incident,
		AIDelay:      cfg.AI.Delay.D(),
		Mute:         notify.NewMute(time.Now),
		Now:          time.Now,
		Logger:       logger,
	})
	sched := collector.NewScheduler(newSink(store, engine, manager, logger), logger, collector.WithMaxJitter(0))
	for _, s := range sets {
		for _, sc := range s.Collectors {
			sched.Add(sc)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := sched.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("scheduler stopped", "err", err)
		}
	}()

	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("scheduler did not stop within 30s")
		}
		sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := manager.Shutdown(sctx); err != nil {
			t.Errorf("incident manager shutdown: %v", err)
		}
		scancel()
		for _, s := range sets {
			if s.Close != nil {
				_ = s.Close()
			}
		}
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
		stopLog()
	})
	return &pipeline{cfg: cfg, store: store, tg: tg}
}

// buildSets constructs the real collectors of every configured target plus
// the change-event source, like the daemon does.
func buildSets(cfg *config.Config, getenv func(string) string, logger *slog.Logger) ([]domain.TargetSet, error) {
	var sets []domain.TargetSet
	fail := func(err error) ([]domain.TargetSet, error) {
		for _, s := range sets {
			if s.Close != nil {
				_ = s.Close()
			}
		}
		return nil, err
	}
	for _, t := range cfg.Targets {
		var (
			s   domain.TargetSet
			err error
		)
		switch t.Type {
		case config.TypeHTTP:
			s, err = httpcollector.New(t, cfg.Intervals)
		case config.TypeMySQL:
			s, err = mysql.New(t, cfg.Intervals, getenv, mysql.WithLogger(logger))
		case config.TypeRedis:
			s, err = redis.New(t, cfg.Intervals, getenv, redis.WithLogger(logger))
		default:
			err = fmt.Errorf("type %q not used by the fault-injection scenarios", t.Type)
		}
		if err != nil {
			return fail(fmt.Errorf("target %q: %w", t.Name, err))
		}
		sets = append(sets, s)
	}
	cs, err := change.New(cfg.Change, cfg.Intervals, change.WithReplayLookback(cfg.Incident.ChangeLookback.D()))
	if err != nil {
		return fail(fmt.Errorf("change sources: %w", err))
	}
	return append(sets, cs), nil
}

// newSink mirrors the daemon's sink: persist, evaluate rules, hand alert
// transitions to the incident manager.
func newSink(store domain.Store, engine *rule.Engine, manager *incident.Manager, logger *slog.Logger) func(context.Context, domain.CollectResult) {
	return func(ctx context.Context, r domain.CollectResult) {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := store.SaveResult(sctx, r); err != nil {
			logger.Warn("save result", "target", r.Target, "err", err)
		}
		cancel()
		for _, ev := range engine.Observe(r) {
			hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			if err := manager.Handle(hctx, ev); err != nil {
				logger.Error("handle alert", "rule", ev.Rule, "target", ev.Target, "state", ev.State, "err", err)
			}
			cancel()
		}
	}
}

// testLogger logs to the test output until stop is called (background
// goroutines may still log briefly after the test body returns).
func testLogger(t *testing.T) (*slog.Logger, func()) {
	w := &testWriter{t: t}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo})), w.stop
}

type testWriter struct {
	mu      sync.Mutex
	t       *testing.T
	stopped bool
}

func (w *testWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopped {
		w.t.Log(strings.TrimRight(string(p), "\n"))
	}
	return len(p), nil
}

func (w *testWriter) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
}

// ---------------------------------------------------------------------------
// Assertions on the fake Telegram's recorded messages
// ---------------------------------------------------------------------------

// texts returns the text of every sendMessage and editMessageText call, in
// arrival order (a first alert is often sent provisionally and completed by
// an edit, so both count).
func (p *pipeline) texts() []string {
	var out []string
	for _, c := range p.tg.Calls() {
		if c.Method == "sendMessage" || c.Method == "editMessageText" {
			out = append(out, c.Text())
		}
	}
	return out
}

// containsAll matches a text containing every substring.
func containsAll(subs ...string) func(string) bool {
	return func(s string) bool {
		for _, sub := range subs {
			if !strings.Contains(s, sub) {
				return false
			}
		}
		return true
	}
}

// waitText waits until some sent or edited message matches and returns it.
func (p *pipeline) waitText(t *testing.T, timeout time.Duration, what string, match func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		for _, s := range p.texts() {
			if match(s) {
				return s
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no Telegram message %s within %s; got:\n%s", what, timeout, p.dump())
		}
		time.Sleep(pollEvery)
	}
}

// waitAlert waits for an incident message containing every substring and
// returns its incident number and text.
func (p *pipeline) waitAlert(t *testing.T, subs ...string) (int64, string) {
	t.Helper()
	text := p.waitText(t, waitFire, fmt.Sprintf("with %q", subs), func(s string) bool {
		return strings.Contains(s, "인시던트 #") && containsAll(subs...)(s)
	})
	return incidentNumber(t, text), text
}

// waitRecovery waits for the recovery message of incident id that contains
// every substring.
func (p *pipeline) waitRecovery(t *testing.T, id int64, subs ...string) string {
	t.Helper()
	head := fmt.Sprintf("✅ 복구 #%d ", id)
	return p.waitText(t, waitRecover, fmt.Sprintf("recovering #%d with %q", id, subs), func(s string) bool {
		return strings.HasPrefix(s, head) && containsAll(subs...)(s)
	})
}

// countRecoveries counts recovery messages.
func (p *pipeline) countRecoveries() int {
	n := 0
	for _, s := range p.texts() {
		if strings.HasPrefix(s, "✅ 복구 #") {
			n++
		}
	}
	return n
}

// assertSilentAbout fails if any message mentions one of names, and checks
// that every message went to the configured alert chat.
func (p *pipeline) assertSilentAbout(t *testing.T, names ...string) {
	t.Helper()
	for _, c := range p.tg.Calls() {
		if c.Method != "sendMessage" && c.Method != "editMessageText" {
			continue
		}
		if c.ChatID() != alertChat {
			t.Errorf("%s to chat %d, want %d", c.Method, c.ChatID(), alertChat)
		}
		for _, n := range names {
			if strings.Contains(c.Text(), n) {
				t.Errorf("message mentions unrelated target %q:\n%s", n, c.Text())
			}
		}
	}
}

// dump renders every recorded message for failure output.
func (p *pipeline) dump() string {
	var b strings.Builder
	for i, c := range p.tg.Calls() {
		fmt.Fprintf(&b, "--- %d %s (message_id %d)\n%s\n", i, c.Method, c.MessageID, c.Text())
	}
	if b.Len() == 0 {
		return "(no calls)"
	}
	return b.String()
}

var incidentRE = regexp.MustCompile(`인시던트 #(\d+)`)

func incidentNumber(t *testing.T, text string) int64 {
	t.Helper()
	m := incidentRE.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no incident number in:\n%s", text)
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		t.Fatalf("incident number %q: %v", m[1], err)
	}
	return id
}

// waitEvidence waits until the stored analysis context of incident id has
// an evidence item of kind whose summary contains every substring (snapshots
// are taken right after detection and saved with the context).
func (p *pipeline) waitEvidence(t *testing.T, id int64, kind domain.EvidenceKind, subs ...string) domain.EvidenceItem {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last domain.IncidentContext
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ic, err := p.store.LoadContext(ctx, id)
		cancel()
		if err == nil {
			last = ic
			for _, e := range ic.Evidence {
				if e.Kind == kind && containsAll(subs...)(e.Summary) {
					return e
				}
			}
		} else if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("load context #%d: %v", id, err)
		}
		if time.Now().After(deadline) {
			var b strings.Builder
			for _, e := range last.Evidence {
				fmt.Fprintf(&b, "%s [%s] %s\n", e.ID, e.Kind, e.Summary)
			}
			t.Fatalf("incident #%d: no %s evidence with %q; evidence:\n%s", id, kind, subs, b.String())
		}
		time.Sleep(pollEvery)
	}
}

// waitUntil polls cond until it holds or timeout elapses.
func waitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(pollEvery)
	}
}
