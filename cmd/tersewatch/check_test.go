package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/ai"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/storage"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

const (
	checkToken = "777:CHECK-SECRET-TOKEN"
	checkKey   = "sk-ant-check-key-0000000000"
)

// fakeCollector returns fixed metrics, or err, or blocks until ctx ends.
type fakeCollector struct {
	target  string
	tier    domain.Tier
	up      *bool
	metrics []string
	err     error
	block   bool
	calls   atomic.Int32
}

func (f *fakeCollector) Name() string { return f.target + "/" + string(f.tier) }

func (f *fakeCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	f.calls.Add(1)
	if f.block {
		<-ctx.Done()
		return domain.CollectResult{}, ctx.Err()
	}
	if f.err != nil {
		return domain.CollectResult{}, f.err
	}
	r := domain.CollectResult{Target: f.target, Tier: f.tier, At: time.Now(), Up: f.up}
	for _, m := range f.metrics {
		r.Metrics = append(r.Metrics, domain.Metric{Target: f.target, Name: m, Value: 1})
	}
	return r, nil
}

type fakeSnap struct {
	items int
	err   error
}

func (s fakeSnap) Snapshot(context.Context) (domain.Evidence, error) {
	return domain.Evidence{Items: make([]domain.EvidenceItem, s.items)}, s.err
}

func boolPtr(b bool) *bool { return &b }

// fakeTargets maps target name -> TargetSet builder for the host and mysql types.
func fakeTargets(sets map[string]func() (domain.TargetSet, error)) constructors {
	ctor := func(t config.Target, _ *config.Config, _ func(string) string, _ *slog.Logger) (domain.TargetSet, error) {
		b, ok := sets[t.Name]
		if !ok {
			return domain.TargetSet{Target: t.Name}, nil
		}
		return b()
	}
	return constructors{
		byType: map[config.TargetType]targetCtor{config.TypeHost: ctor, config.TypeMySQL: ctor},
		change: func(*config.Config) (domain.TargetSet, error) { return domain.TargetSet{Target: "change"}, nil },
	}
}

func set(target string, snap domain.Snapshotter, cs ...*fakeCollector) func() (domain.TargetSet, error) {
	return func() (domain.TargetSet, error) {
		s := domain.TargetSet{Target: target, Snapshotter: snap}
		for _, c := range cs {
			s.Collectors = append(s.Collectors, domain.ScheduledCollector{Collector: c, Target: target, Tier: c.tier, Timeout: time.Second})
		}
		return s, nil
	}
}

// fakeAnthropicModels answers GET /v1/models/{id} with status.
func fakeAnthropicModels(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		code := status
		if r.Header.Get("X-Api-Key") != checkKey {
			code = http.StatusUnauthorized
		}
		if code != http.StatusOK {
			w.WriteHeader(code)
			fmt.Fprint(w, `{"type":"error","error":{"type":"x","message":"nope"}}`)
			return
		}
		fmt.Fprintf(w, `{"type":"model","id":%q,"display_name":"x","created_at":"2026-01-01T00:00:00Z"}`, strings.TrimPrefix(r.URL.Path, "/v1/models/"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

type checkFixture struct {
	cfg *config.Config
	tg  *testutil.TelegramServer
	env map[string]string
	out bytes.Buffer
	c   *checker
}

func newCheckFixture(t *testing.T, rules string, ctors constructors, aiStatus int, tgOpts ...testutil.TelegramOption) *checkFixture {
	t.Helper()
	f := &checkFixture{tg: testutil.NewTelegramServer(t, checkToken, tgOpts...)}
	f.cfg = parseConfig(t, fmt.Sprintf(`
data_dir: %s
telegram: {chat_ids: [11, 22], api_base: %s}
targets:
  - {name: h, type: host}
  - name: db
    type: mysql
    mysql: {dsn_env: TW_DSN}
rules:
%s`, t.TempDir(), f.tg.URL, rules))
	f.env = map[string]string{"TERSEWATCH_TELEGRAM_TOKEN": checkToken, "TW_DSN": "user@tcp(db)/"}
	var aiOpts []ai.Option
	if aiStatus != 0 {
		f.env["ANTHROPIC_API_KEY"] = checkKey
		aiOpts = []ai.Option{ai.WithBaseURL(fakeAnthropicModels(t, aiStatus).URL), ai.WithMaxRetries(0)}
	}
	f.c = &checker{cfg: f.cfg, getenv: func(k string) string { return f.env[k] }, out: &f.out,
		logger: slog.New(slog.DiscardHandler), ctors: ctors, aiOpts: aiOpts, sampleGap: time.Millisecond}
	return f
}

func (f *checkFixture) run(t *testing.T) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := f.c.run(ctx)
	out := f.out.String()
	for _, secret := range []string{checkToken, checkKey, "CHECK-SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q in output:\n%s", secret, out)
		}
	}
	return out, err
}

func wantLines(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(out, l) {
			t.Errorf("output lacks %q:\n%s", l, out)
		}
	}
}

func healthyTargets() (constructors, *fakeCollector) {
	hostMetrics := &fakeCollector{target: "h", tier: domain.TierMetrics, metrics: []string{"cpu.percent", "disk.used_percent"}}
	return fakeTargets(map[string]func() (domain.TargetSet, error){
		"h": set("h", nil, &fakeCollector{target: "h", tier: domain.TierLiveness, up: boolPtr(true)}, hostMetrics),
		"db": set("db", fakeSnap{items: 3},
			&fakeCollector{target: "db", tier: domain.TierLiveness, up: boolPtr(true)},
			&fakeCollector{target: "db", tier: domain.TierHeavy, metrics: []string{"mysql.threads_connected"}}),
	}), hostMetrics
}

func TestCheckAllOK(t *testing.T) {
	ctors, hostMetrics := healthyTargets()
	f := newCheckFixture(t, `
  - {name: disk, target: h, metric: disk.used_percent, op: ">", value: 90}
  - {name: down, target: "*", metric: up, op: "==", value: 0}
  - {name: conns, target: db, metric: mysql.threads_connected, op: ">", value: 100}
`, ctors, 0, testutil.WithBotPrivacy(true))
	out, err := f.run(t)
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantLines(t, out,
		"OK   config: 2 chat(s)",
		"OK   target h (host): 3 metrics",
		"OK   target db (mysql): 2 metrics, snapshot 3 evidence items",
		"OK   telegram: bot @"+testutil.TestBotUsername,
		"OK   telegram: 2 chat(s) configured (add -send-test",
		"OK   ai: disabled (ANTHROPIC_API_KEY is not set)",
		"does not exist yet; run will create it",
		"0 FAIL, 0 WARN")
	if n := hostMetrics.calls.Load(); n != 2 {
		t.Errorf("metrics collector ran %d times, want 2 (two samples for rates)", n)
	}
	if n := len(f.tg.CallsTo("sendMessage")); n != 0 {
		t.Errorf("sent %d messages without -send-test", n)
	}
	if m, _ := filepath.Glob(filepath.Join(f.cfg.DataDir, "*")); len(m) != 0 {
		t.Errorf("check created files in data_dir: %v", m)
	}
}

func TestCheckReportsEveryProblem(t *testing.T) {
	ctors := fakeTargets(map[string]func() (domain.TargetSet, error){
		"h": set("h", fakeSnap{err: errors.New("snapshot denied")},
			&fakeCollector{target: "h", tier: domain.TierLiveness, up: boolPtr(false)},
			&fakeCollector{target: "h", tier: domain.TierMetrics, metrics: []string{"disk.used_percent"}},
			&fakeCollector{target: "h", tier: domain.TierHeavy, err: errors.New("Error 1227: PROCESS privilege required")}),
		"db": func() (domain.TargetSet, error) {
			return domain.TargetSet{}, errors.New("dial tcp: connection refused")
		},
	})
	f := newCheckFixture(t, `
  - {name: disk-typo, target: h, metric: disk.usedpercent, op: ">", value: 90}
  - {name: redis-on-host, target: h, metric: redis.memory_usage_percent, op: ">", value: 90}
  - {name: any-redis, target: "*", metric: redis.evicted_keys, op: ">", value: 0}
  - {name: db-rule, target: db, metric: mysql.nope, op: ">", value: 0}
`, ctors, http.StatusNotFound, testutil.WithHandler(func(c testutil.TelegramCall) (int, string) {
		if c.Method == "sendMessage" && c.ChatID() == 22 {
			return http.StatusForbidden, testutil.APIError(http.StatusForbidden, "Forbidden: bot was kicked from the group chat")
		}
		return 0, ""
	}))
	f.c.sendTest = true
	out, err := f.run(t)
	if err == nil {
		t.Fatalf("want failure\n%s", out)
	}
	wantLines(t, out,
		"FAIL target h (host): heavy: Error 1227: PROCESS privilege required",
		"FAIL target h (host): liveness check reports the target down",
		"FAIL target h (host): snapshot: snapshot denied",
		"FAIL target db (mysql): dial tcp: connection refused",
		"WARN telegram: privacy mode is on",
		"OK   telegram: chat 11: test message sent",
		"FAIL telegram: chat 22:", "bot was blocked or removed",
		"FAIL ai: model claude-sonnet-5-5: HTTP 404: unknown model",
	)
	// Targets that failed (h: heavy tier, db: never built) have unknown
	// metrics: their rules are not second-guessed.
	if strings.Contains(out, "WARN rule") {
		t.Errorf("rule of a failed target warned:\n%s", out)
	}
	// Joined multi-line errors stay one line per finding.
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(l, "OK ") && !strings.HasPrefix(l, "WARN ") && !strings.HasPrefix(l, "FAIL ") &&
			!strings.HasPrefix(l, "tersewatch ") && !strings.Contains(l, " FAIL, ") {
			t.Errorf("stray line %q", l)
		}
	}
	sends := f.tg.CallsTo("sendMessage")
	if len(sends) != 2 || !strings.HasPrefix(sends[0].Text(), "✅ TerseWatch 연결 테스트") {
		t.Fatalf("sends = %+v", sends)
	}
	if !strings.Contains(err.Error(), "problem(s) found") {
		t.Errorf("err = %v", err)
	}
}

func TestCheckExplainsAccountConnectionLimit(t *testing.T) {
	limit := errors.New("Error 1226 (42000): User 'tersewatch' has exceeded the 'max_user_connections' resource (current value: 2)")
	ctors := fakeTargets(map[string]func() (domain.TargetSet, error){
		"db": set("db", fakeSnap{err: limit}, &fakeCollector{target: "db", tier: domain.TierMetrics, err: limit}),
	})
	f := newCheckFixture(t, " []\n", ctors, 0)
	out, err := f.run(t)
	if err == nil {
		t.Fatalf("connection limit not reported as a failure:\n%s", out)
	}
	if n := strings.Count(out, "probably by the running daemon"); n != 2 {
		t.Errorf("hint shown %d times, want 2 (metrics, snapshot):\n%s", n, out)
	}
}

func TestCheckTelegramBadToken(t *testing.T) {
	ctors, _ := healthyTargets()
	f := newCheckFixture(t, "", ctors, http.StatusOK)
	f.env["TERSEWATCH_TELEGRAM_TOKEN"] = "777:WRONG"
	out, err := f.run(t)
	if err == nil {
		t.Fatalf("want failure\n%s", out)
	}
	wantLines(t, out, "FAIL telegram: getMe:", "the bot token is invalid",
		"OK   ai: key accepted, model claude-sonnet-5-5 available")
	if strings.Contains(out, "777:WRONG") {
		t.Fatalf("token in output:\n%s", out)
	}
}

func TestCheckAIBadKey(t *testing.T) {
	ctors, _ := healthyTargets()
	f := newCheckFixture(t, "", ctors, http.StatusOK)
	f.env["ANTHROPIC_API_KEY"] = "sk-ant-wrong"
	out, err := f.run(t)
	if err == nil {
		t.Fatalf("want failure\n%s", out)
	}
	wantLines(t, out, "FAIL ai: model claude-sonnet-5-5: HTTP 401: the API key was rejected")
}

func TestCheckStorageNeverMigrates(t *testing.T) {
	ctors, _ := healthyTargets()
	f := newCheckFixture(t, "", ctors, 0)
	path := filepath.Join(f.cfg.DataDir, "tersewatch.db")
	s, err := storage.Open(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version > 1`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	out, err := f.run(t)
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantLines(t, out, "schema v1; run will migrate it to v", "(check does not migrate)")
	st, err := storage.PeekSchema(context.Background(), path)
	if err != nil || st.Current != 1 {
		t.Fatalf("check migrated the db: %+v %v", st, err)
	}
}

// A hanging collector cannot hold the check past its total bound.
func TestCheckIsBounded(t *testing.T) {
	ctors := fakeTargets(map[string]func() (domain.TargetSet, error){
		"h": func() (domain.TargetSet, error) {
			return domain.TargetSet{Target: "h", Collectors: []domain.ScheduledCollector{{
				Collector: &fakeCollector{target: "h", tier: domain.TierHeavy, block: true}, Target: "h", Tier: domain.TierHeavy, Timeout: time.Hour,
			}}}, nil
		},
	})
	f := newCheckFixture(t, "", ctors, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := f.c.run(ctx)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("check took %v", d)
	}
	if err == nil || !strings.Contains(f.out.String(), "FAIL target h (host): heavy:") {
		t.Fatalf("err = %v\n%s", err, f.out.String())
	}
}

func TestCheckCommandFlags(t *testing.T) {
	var out, errb bytes.Buffer
	if err := runCLI(context.Background(), []string{"check", "-h"}, noEnv, &out, &errb); err != nil {
		t.Fatal(err)
	}
	for _, flagName := range []string{"-config", "-send-test", "-timeout"} {
		if !strings.Contains(errb.String(), flagName) {
			t.Errorf("check -h lacks %s: %s", flagName, errb.String())
		}
	}
	// Preflight problems are FAIL lines of check too, and no network
	// is needed to report them (empty token: telegram is skipped).
	out.Reset()
	err := runCLI(context.Background(), []string{"check", "-config", unready(t), "-timeout", "10s"}, noEnv, &out, &errb)
	if err == nil {
		t.Fatalf("want failure:\n%s", out.String())
	}
	wantLines(t, out.String(), "FAIL config: telegram.chat_ids", "FAIL telegram: bot token variable TERSEWATCH_TELEGRAM_TOKEN is not set",
		"FAIL target db (mysql):", "WARN heartbeat:")
}

func TestCheckWarnsUnobservedRuleMetrics(t *testing.T) {
	ctors, _ := healthyTargets()
	f := newCheckFixture(t, `
  - {name: disk-typo, target: h, metric: disk.usedpercent, op: ">", value: 90}
  - {name: redis-on-host, target: h, metric: redis.memory_usage_percent, op: ">", value: 90}
  - {name: any-redis, target: "*", metric: redis.evicted_keys, op: ">", value: 0}
  - {name: ok-any, target: "*", metric: mysql.threads_connected, op: ">", value: 0}
`, ctors, 0, testutil.WithBotPrivacy(true))
	out, err := f.run(t)
	if err != nil {
		t.Fatalf("WARN must not fail the check: %v\n%s", err, out)
	}
	wantLines(t, out,
		"WARN rule disk-typo: metric disk.usedpercent was not reported by target h",
		"WARN rule redis-on-host: metric redis.memory_usage_percent was not reported by target h",
		"WARN rule any-redis: metric redis.evicted_keys was not reported by any target",
		"0 FAIL, 3 WARN")
	if strings.Contains(out, "rule ok-any") {
		t.Errorf("observed metric warned:\n%s", out)
	}
}

func TestCheckLineFoldsMultilineErrors(t *testing.T) {
	var out bytes.Buffer
	c := &checker{out: &out}
	c.line("FAIL", "x: %v", errors.Join(errors.New("a"), errors.New("b")))
	if got := out.String(); got != "FAIL x: a | b\n" {
		t.Fatalf("line = %q", got)
	}
}

// Metrics a docker target reports under its target_map targets count for
// those targets; when the docker target fails they are unknown, not missing.
func TestCheckRulesSeeTargetMappedDockerMetrics(t *testing.T) {
	const rules = `
  - {name: mem, target: h, metric: docker.mem_percent, op: ">", value: 90}
  - {name: down, target: "*", metric: docker.up, op: "==", value: 0}
`
	for name, tc := range map[string]struct {
		dockerErr error
		metrics   []string
		warnings  int
	}{
		"mapped":        {metrics: []string{"docker.up", "docker.mem_percent"}},
		"not reported":  {metrics: []string{"docker.up"}, warnings: 1},
		"docker failed": {dockerErr: errors.New("proxy refused")},
	} {
		t.Run(name, func(t *testing.T) {
			ctors, _ := healthyTargets()
			ctors.byType[config.TypeDocker] = func(config.Target, *config.Config, func(string) string, *slog.Logger) (domain.TargetSet, error) {
				// The collector's metrics belong to target h, not to "containers".
				mapped := &fakeCollector{target: "h", tier: domain.TierMetrics, metrics: tc.metrics, err: tc.dockerErr}
				return set("containers", nil, mapped)()
			}
			f := newCheckFixture(t, rules, ctors, 0)
			f.cfg.Targets = append(f.cfg.Targets, config.Target{Name: "containers", Type: config.TypeDocker})
			out, _ := f.run(t)
			if n := strings.Count(out, "WARN rule"); n != tc.warnings {
				t.Errorf("rule warnings = %d, want %d:\n%s", n, tc.warnings, out)
			}
			if tc.dockerErr == nil {
				wantLines(t, out, fmt.Sprintf("target containers (docker): 0 metrics, %d for h", len(tc.metrics)))
			}
		})
	}
}
