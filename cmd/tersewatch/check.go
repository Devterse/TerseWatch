package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/ai"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/storage"
)

const (
	defaultCheckTimeout = 60 * time.Second
	// checkSampleGap separates the two collection rounds, so metrics that
	// are rates or deltas of two samples (CPU %, QPS) show up.
	defaultCheckSampleGap = 2 * time.Second
	checkProbeTimeout     = 15 * time.Second
	checkTestMessage      = "✅ TerseWatch 연결 테스트"
)

// checker runs `tersewatch check`: every external dependency once, without
// the daemon. Each finding is one line: OK, WARN or FAIL with the reason.
// Collectors are the same read-only collectors the daemon uses; nothing is
// stored and the database is never created or migrated.
type checker struct {
	cfg      *config.Config
	getenv   func(string) string
	out      io.Writer
	logger   *slog.Logger
	sendTest bool

	ctors     constructors  // zero: real collectors
	hc        *http.Client  // nil: default client
	aiOpts    []ai.Option   // tests: fake Anthropic server
	sampleGap time.Duration // 0: defaultCheckSampleGap

	// dockerUnknown: a docker target failed, so which docker.* metrics its
	// target_map targets would get is not known (set by checkTargets).
	dockerUnknown bool

	mu    sync.Mutex
	fails int
	warns int
}

func (c *checker) line(level, format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch level {
	case "FAIL":
		c.fails++
	case "WARN":
		c.warns++
	}
	// One finding per line: joined errors (one per meter, ...) are folded.
	msg := strings.Join(strings.Fields(strings.ReplaceAll(fmt.Sprintf(format, args...), "\n", " | ")), " ")
	fmt.Fprintf(c.out, "%-4s %s\n", level, msg)
}

func checkCommand(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "config.yaml", "config file")
	sendTest := fs.Bool("send-test", false, "send one test message to each telegram.chat_ids chat")
	timeout := fs.Duration("timeout", defaultCheckTimeout, "bound on the whole check")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	c := &checker{cfg: cfg, getenv: getenv, out: stdout, logger: slog.New(slog.DiscardHandler), sendTest: *sendTest}
	return c.run(ctx)
}

// run performs every check and returns an error iff any line is FAIL.
func (c *checker) run(ctx context.Context) error {
	fmt.Fprintf(c.out, "tersewatch %s check: %d targets, %d rules\n", version, len(c.cfg.Targets), len(c.cfg.Rules))
	c.checkConfig()
	observed := c.checkTargets(ctx)
	c.checkRules(observed)
	c.checkTelegram(ctx)
	c.checkAI(ctx)
	c.checkStorage(ctx)
	if ctx.Err() != nil {
		c.line("FAIL", "check: time limit reached (%v); later checks may be incomplete", ctx.Err())
	}
	fmt.Fprintf(c.out, "%d FAIL, %d WARN\n", c.fails, c.warns)
	if c.fails > 0 {
		return fmt.Errorf("check: %d problem(s) found", c.fails)
	}
	return nil
}

func (c *checker) checkConfig() {
	if err := c.cfg.Preflight(c.getenv); err != nil {
		for _, msg := range errorLines(err) {
			c.line("FAIL", "config: %s", msg)
		}
	} else {
		c.line("OK", "config: %d chat(s), required environment variables set", len(c.cfg.Telegram.ChatIDs))
	}
	if w := heartbeatWarning(c.cfg, c.getenv); w != "" {
		c.line("WARN", "%s", w)
	}
}

// errorLines splits an errors.Join result into its messages.
func errorLines(err error) []string {
	var out []string
	for _, l := range strings.Split(err.Error(), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// heartbeatWarning returns a warning when heartbeat.url_env names a variable
// that is empty: the external dead-man's switch is then silently off.
func heartbeatWarning(cfg *config.Config, getenv func(string) string) string {
	env := cfg.Heartbeat.URLEnv
	if env == "" || strings.TrimSpace(getenv(env)) != "" {
		return ""
	}
	return "heartbeat: heartbeat.url_env names " + env + " but it is not set: the external heartbeat is off"
}

// observedSet is the metric names each target reported ("up" when a
// liveness result came back).
type observedSet map[string]map[string]bool

// targetReport is the outcome of collecting one target set.
type targetReport struct {
	name, typ  string
	buildErr   error
	failures   []string // "<tier>: <err>"
	down       bool
	metrics    map[string]bool
	mapped     observedSet // metrics reported for other targets (docker.target_map)
	results    int         // successful collects; -1: the set has nothing to check
	collectors int
	snapItems  int
	snapErr    error
	snapshot   bool
}

func (c *checker) checkTargets(ctx context.Context) observedSet {
	// Collectors get at most half of the remaining time, so a hanging
	// target still leaves room for the Telegram, AI and storage checks.
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(dl)/2)
		defer cancel()
	}
	byType := c.ctors.byType
	if byType == nil {
		byType = realTargetCtors()
	}
	changeCtor := c.ctors.change
	if changeCtor == nil {
		changeCtor = realChangeCtor
	}
	reports := make([]*targetReport, len(c.cfg.Targets)+1)
	var wg sync.WaitGroup
	run := func(i int, rep *targetReport, build func() (domain.TargetSet, error)) {
		reports[i] = rep
		s, err := build()
		if err != nil {
			rep.buildErr = err
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.collectSet(ctx, s, rep)
		}()
	}
	for i, t := range c.cfg.Targets {
		rep := &targetReport{name: t.Name, typ: string(t.Type), metrics: map[string]bool{}}
		run(i, rep, func() (domain.TargetSet, error) {
			ctor, ok := byType[t.Type]
			if !ok {
				return domain.TargetSet{}, fmt.Errorf("unsupported type %q", t.Type)
			}
			return ctor(t, c.cfg, c.getenv, c.logger)
		})
	}
	run(len(c.cfg.Targets), &targetReport{name: config.ReservedChangeTarget, typ: "change", metrics: map[string]bool{}},
		func() (domain.TargetSet, error) { return changeCtor(c.cfg) })
	wg.Wait()

	observed := observedSet{}
	for _, rep := range reports {
		c.reportTarget(rep, observed)
	}
	// A docker target reports the metrics of a target_map container under
	// the mapped target, so they count there. A mapped target that failed
	// itself stays unknown.
	for _, rep := range reports {
		for target, names := range rep.mapped {
			if own, ok := observed[target]; ok {
				maps.Copy(own, names)
			} else {
				observed[rep.name+"/"+target] = names // still seen by target: "*" rules
			}
		}
		if rep.typ == string(config.TypeDocker) && observed[rep.name] == nil {
			c.dockerUnknown = true
		}
	}
	return observed
}

// collectSet runs every collector of s twice (all tiers) and its
// Snapshotter once, then closes s.
func (c *checker) collectSet(ctx context.Context, s domain.TargetSet, rep *targetReport) {
	defer func() {
		if s.Close != nil {
			if err := s.Close(); err != nil {
				c.logger.Warn("close target", "target", s.Target, "err", err)
			}
		}
	}()
	if len(s.Collectors) == 0 && s.Snapshotter == nil {
		rep.results = -1 // nothing to check (e.g. no change sources configured)
		return
	}
	rep.collectors = len(s.Collectors)
	gap := c.sampleGap
	if gap <= 0 {
		gap = defaultCheckSampleGap
	}
	failed := map[string]string{}
rounds:
	for round := range 2 {
		if round > 0 {
			select {
			case <-ctx.Done():
				break rounds
			case <-time.After(gap):
			}
		}
		for _, sc := range s.Collectors {
			timeout := sc.Timeout
			if timeout <= 0 {
				timeout = c.cfg.Intervals.Timeout.D()
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			r, err := sc.Collector.Collect(cctx)
			cancel()
			tier := string(sc.Tier)
			if err != nil {
				failed[tier] = err.Error()
				continue
			}
			rep.results++
			if r.Up != nil {
				rep.metrics[domain.MetricUp] = true
				if !*r.Up {
					rep.down = true
				}
			}
			for _, m := range r.Metrics {
				target := m.Target
				if target == "" {
					target = r.Target
				}
				if target == "" || target == s.Target {
					rep.metrics[m.Name] = true
					continue
				}
				if rep.mapped == nil {
					rep.mapped = observedSet{}
				}
				if rep.mapped[target] == nil {
					rep.mapped[target] = map[string]bool{}
				}
				rep.mapped[target][m.Name] = true
			}
		}
	}
	for tier, msg := range failed {
		rep.failures = append(rep.failures, tier+": "+msg)
	}
	sort.Strings(rep.failures)
	if s.Snapshotter != nil {
		rep.snapshot = true
		sctx, cancel := context.WithTimeout(ctx, max(c.cfg.Intervals.Timeout.D(), 5*time.Second))
		ev, err := s.Snapshotter.Snapshot(sctx)
		cancel()
		rep.snapItems, rep.snapErr = len(ev.Items), err
	}
}

func (c *checker) reportTarget(rep *targetReport, observed observedSet) {
	label := fmt.Sprintf("target %s (%s)", rep.name, rep.typ)
	if rep.typ == "change" {
		label = "change sources"
	}
	switch {
	case rep.buildErr != nil:
		c.line("FAIL", "%s: %v", label, rep.buildErr)
		return
	case rep.results < 0:
		return
	}
	if len(rep.failures) == 0 {
		// Rule metrics are judged only on fully collected targets: a
		// failing collector already has a FAIL line, its metrics are unknown.
		observed[rep.name] = rep.metrics
	}
	for _, f := range rep.failures {
		c.line("FAIL", "%s: %s%s", label, f, connLimitHint(f))
	}
	if rep.down {
		c.line("FAIL", "%s: liveness check reports the target down", label)
	}
	if rep.snapErr != nil {
		c.line("FAIL", "%s: snapshot: %v%s", label, rep.snapErr, connLimitHint(rep.snapErr.Error()))
	}
	if rep.collectors > 0 && rep.results == 0 && len(rep.failures) == 0 {
		c.line("FAIL", "%s: no collector finished within the time limit", label)
		return
	}
	if len(rep.failures) == 0 && !rep.down {
		msg := fmt.Sprintf("%s: %d metrics", label, len(rep.metrics))
		for _, target := range slices.Sorted(maps.Keys(rep.mapped)) {
			msg += fmt.Sprintf(", %d for %s", len(rep.mapped[target]), target)
		}
		if rep.snapshot && rep.snapErr == nil {
			msg += fmt.Sprintf(", snapshot %d evidence items", rep.snapItems)
		}
		c.line("OK", "%s", msg)
	}
}

// connLimitHint explains a refusal by the database account's own connection
// limit (error 1226): the running daemon already holds up to max_conns of it,
// so the target itself may be fine.
func connLimitHint(msg string) string {
	if !strings.Contains(msg, "max_user_connections") {
		return ""
	}
	return " (the account's connection limit is used up, probably by the running daemon: raise MAX_USER_CONNECTIONS to 4 as in deploy/mysql-readonly.sql, or stop the daemon while checking)"
}

// checkRules warns about every rule metric that no matching target
// reported: a typo, a metric of another target type, or a collector
// feature that is off.
func (c *checker) checkRules(observed observedSet) {
	for _, r := range c.cfg.Rules {
		if c.dockerUnknown && strings.HasPrefix(r.Metric, "docker.") {
			continue // the docker target already has a FAIL line
		}
		if r.Target == "*" {
			seen, checked := false, false
			for _, m := range observed {
				checked = true
				seen = seen || m[r.Metric]
			}
			if checked && !seen {
				c.line("WARN", "rule %s: metric %s was not reported by any target (typo, wrong target type or feature off?)", r.Name, r.Metric)
			}
			continue
		}
		m, ok := observed[r.Target]
		if !ok {
			continue // target failed to build or collect: already a FAIL line
		}
		if !m[r.Metric] {
			c.line("WARN", "rule %s: metric %s was not reported by target %s (typo, wrong target type or feature off?)", r.Name, r.Metric, r.Target)
		}
	}
}

func (c *checker) httpClient() *http.Client {
	if c.hc != nil {
		return c.hc
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (c *checker) checkTelegram(ctx context.Context) {
	token := strings.TrimSpace(c.getenv(c.cfg.Telegram.TokenEnv))
	if token == "" {
		c.line("FAIL", "telegram: bot token variable %s is not set; skipped", c.cfg.Telegram.TokenEnv)
		return
	}
	tg := notify.NewTelegram(c.cfg.Telegram, token, c.httpClient(), c.logger)
	me, err := tg.GetMe(ctx)
	if err != nil {
		c.line("FAIL", "telegram: getMe: %v%s", err, telegramHint(err))
		return
	}
	c.line("OK", "telegram: bot @%s", me.Username)
	if !me.CanReadAllGroupMessages {
		c.line("WARN", "telegram: privacy mode is on: in groups the bot sees only /commands and replies to it, so plain \"#42 더 자세히\" is not seen (turn it off with @BotFather /setprivacy, or use /incident 42)")
	}
	if !c.sendTest {
		c.line("OK", "telegram: %d chat(s) configured (add -send-test to send a test message to each)", len(c.cfg.Telegram.ChatIDs))
		return
	}
	host, _ := os.Hostname()
	text := fmt.Sprintf("%s\n호스트: %s · 대상 %d개 · 버전 %s", checkTestMessage, host, len(c.cfg.Targets), version)
	for _, chat := range c.cfg.Telegram.ChatIDs {
		if _, err := tg.SendTracked(ctx, domain.AlertMessage{Kind: domain.MsgReply, ChatID: chat, Text: text}); err != nil {
			c.line("FAIL", "telegram: chat %d: %v%s", chat, err, telegramHint(err))
			continue
		}
		c.line("OK", "telegram: chat %d: test message sent", chat)
	}
}

// telegramHint explains the usual Bot API failures of a fresh setup.
func telegramHint(err error) string {
	var apiErr *notify.APIError
	if !errors.As(err, &apiErr) {
		return ""
	}
	switch apiErr.Code {
	case http.StatusUnauthorized, http.StatusNotFound:
		return " (the bot token is invalid: check the variable named by telegram.token_env)"
	case http.StatusForbidden:
		return " (the bot was blocked or removed from this chat: add it again)"
	case http.StatusBadRequest:
		return " (wrong chat id, the bot is not in the chat yet, or the group was upgraded to a supergroup with a new -100… id)"
	}
	return ""
}

func (c *checker) checkAI(ctx context.Context) {
	key := strings.TrimSpace(c.getenv(c.cfg.AI.APIKeyEnv))
	if key == "" {
		c.line("OK", "ai: disabled (%s is not set): rule-based alerts only", c.cfg.AI.APIKeyEnv)
		return
	}
	pctx, cancel := context.WithTimeout(ctx, checkProbeTimeout)
	defer cancel()
	err := ai.Probe(pctx, c.cfg.AI, key, append([]ai.Option{ai.WithHTTPClient(c.httpClient())}, c.aiOpts...)...)
	if err == nil {
		c.line("OK", "ai: key accepted, model %s available", c.cfg.AI.Model)
		return
	}
	if status, hint, ok := ai.AuthFailure(err); ok {
		c.line("FAIL", "ai: model %s: HTTP %d: %s", c.cfg.AI.Model, status, hint)
		return
	}
	c.line("FAIL", "ai: could not verify key and model %s: %v", c.cfg.AI.Model, err)
}

func (c *checker) checkStorage(ctx context.Context) {
	path := filepath.Join(c.cfg.DataDir, "tersewatch.db")
	st, err := storage.PeekSchema(ctx, path)
	switch {
	case err != nil:
		c.line("FAIL", "storage: %v", err)
	case !st.Exists:
		c.line("OK", "storage: %s does not exist yet; run will create it (schema v%d)", path, st.Latest)
	case st.Current > st.Latest:
		c.line("FAIL", "storage: %s has schema v%d, newer than this binary (v%d): use the newer binary", path, st.Current, st.Latest)
	case st.NeedsMigration():
		c.line("OK", "storage: %s schema v%d; run will migrate it to v%d (check does not migrate)", path, st.Current, st.Latest)
	default:
		c.line("OK", "storage: %s schema v%d (current)", path, st.Current)
	}
}
