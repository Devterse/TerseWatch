package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // report timezone must work on hosts without system tzdata

	"github.com/Devterse/TerseWatch/internal/ai"
	"github.com/Devterse/TerseWatch/internal/bot"
	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/collector/change"
	"github.com/Devterse/TerseWatch/internal/collector/docker"
	"github.com/Devterse/TerseWatch/internal/collector/host"
	httpcollector "github.com/Devterse/TerseWatch/internal/collector/http"
	logcollector "github.com/Devterse/TerseWatch/internal/collector/log"
	"github.com/Devterse/TerseWatch/internal/collector/mysql"
	"github.com/Devterse/TerseWatch/internal/collector/redis"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/incident"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/rule"
	"github.com/Devterse/TerseWatch/internal/selfhealth"
	"github.com/Devterse/TerseWatch/internal/storage"
	"github.com/Devterse/TerseWatch/internal/warning"
)

const (
	saveTimeout     = 5 * time.Second
	handleTimeout   = 15 * time.Second
	shutdownTimeout = 15 * time.Second
	rollupEvery     = 5 * time.Minute
	retentionEvery  = time.Hour
)

// targetCtor builds the collectors of one configured target.
type targetCtor func(t config.Target, cfg *config.Config, getenv func(string) string, logger *slog.Logger) (domain.TargetSet, error)

// constructors are the per-type TargetSet builders used by buildTargetSets.
// The zero value means the real collector packages; tests override fields to
// exercise failure and cleanup paths without real targets.
type constructors struct {
	byType map[config.TargetType]targetCtor                   // nil: realTargetCtors()
	change func(cfg *config.Config) (domain.TargetSet, error) // nil: realChangeCtor
}

func realTargetCtors() map[config.TargetType]targetCtor {
	return map[config.TargetType]targetCtor{
		config.TypeHost: func(t config.Target, cfg *config.Config, _ func(string) string, _ *slog.Logger) (domain.TargetSet, error) {
			return host.New(t, cfg.Intervals)
		},
		config.TypeHTTP: func(t config.Target, cfg *config.Config, _ func(string) string, _ *slog.Logger) (domain.TargetSet, error) {
			return httpcollector.New(t, cfg.Intervals)
		},
		config.TypeLog: func(t config.Target, cfg *config.Config, _ func(string) string, logger *slog.Logger) (domain.TargetSet, error) {
			return logcollector.New(t, cfg.Intervals, logcollector.WithLogger(logger))
		},
		config.TypeMySQL: func(t config.Target, cfg *config.Config, getenv func(string) string, logger *slog.Logger) (domain.TargetSet, error) {
			return mysql.New(t, cfg.Intervals, getenv, mysql.WithLogger(logger))
		},
		config.TypeRedis: func(t config.Target, cfg *config.Config, getenv func(string) string, logger *slog.Logger) (domain.TargetSet, error) {
			return redis.New(t, cfg.Intervals, getenv, redis.WithLogger(logger))
		},
		config.TypeDocker: func(t config.Target, cfg *config.Config, getenv func(string) string, logger *slog.Logger) (domain.TargetSet, error) {
			return docker.New(t, cfg.Intervals, getenv, docker.WithLogger(logger))
		},
	}
}

func realChangeCtor(cfg *config.Config) (domain.TargetSet, error) {
	return change.New(cfg.Change, cfg.Intervals, change.WithReplayLookback(cfg.Incident.ChangeLookback.D()))
}

// buildTargetSets constructs collectors for every configured target plus the
// change-event source. On error, already-built sets are closed.
func buildTargetSets(cfg *config.Config, getenv func(string) string, logger *slog.Logger) ([]domain.TargetSet, error) {
	return constructors{}.build(cfg, getenv, logger)
}

// build constructs every target's set in config order and the change set
// last. On error, already-built sets are closed and the error names the
// failing target.
func (c constructors) build(cfg *config.Config, getenv func(string) string, logger *slog.Logger) ([]domain.TargetSet, error) {
	byType := c.byType
	if byType == nil {
		byType = realTargetCtors()
	}
	changeCtor := c.change
	if changeCtor == nil {
		changeCtor = realChangeCtor
	}
	var sets []domain.TargetSet
	fail := func(err error) ([]domain.TargetSet, error) {
		closeSets(sets, logger)
		return nil, err
	}
	for _, t := range cfg.Targets {
		var (
			s   domain.TargetSet
			err error
		)
		if ctor, ok := byType[t.Type]; ok {
			s, err = ctor(t, cfg, getenv, logger)
		} else {
			err = fmt.Errorf("unsupported type %q", t.Type)
		}
		if err != nil {
			return fail(fmt.Errorf("target %q: %w", t.Name, err))
		}
		sets = append(sets, s)
	}
	cs, err := changeCtor(cfg)
	if err != nil {
		return fail(fmt.Errorf("change sources: %w", err))
	}
	return append(sets, cs), nil
}

func closeSets(sets []domain.TargetSet, logger *slog.Logger) {
	for _, s := range sets {
		if s.Close == nil {
			continue
		}
		if err := s.Close(); err != nil {
			logger.Warn("close target", "target", s.Target, "err", err)
		}
	}
}

// runDaemon wires every component and blocks until ctx is cancelled.
func runDaemon(ctx context.Context, cfg *config.Config, getenv func(string) string, logger *slog.Logger) error {
	c, err := buildComponents(ctx, cfg, getenv, logger)
	if err != nil {
		return err
	}
	defer c.shutdown() //nolint:contextcheck // run ctx is already cancelled at shutdown; shutdown uses its own bounded ctx
	c.run(ctx)
	return nil
}

// components is everything runDaemon wires together. buildComponents
// constructs it; run starts the long-running loops and blocks until ctx is
// cancelled; shutdown releases what was built, in reverse order.
type components struct {
	cfg    *config.Config
	logger *slog.Logger

	store      *storage.SQLite
	sets       []domain.TargetSet
	telegram   *notify.Telegram
	mute       *notify.Mute
	aiEnabled  bool
	aiProbe    func(context.Context) // nil: AI disabled; checks key and model once at start
	reportLoc  *time.Location
	engine     *rule.Engine
	trendRules []config.Rule
	manager    *incident.Manager
	sched      *collector.Scheduler
	bot        *bot.Bot
	warning    *warning.Checker
	heartbeat  *notify.Heartbeat // nil: no heartbeat URL configured
	health     *selfhealth.Tracker
}

// buildComponents constructs every component without starting any loop. On
// error, whatever was already built is released.
func buildComponents(ctx context.Context, cfg *config.Config, getenv func(string) string, logger *slog.Logger) (_ *components, err error) {
	token := getenv(cfg.Telegram.TokenEnv)
	if token == "" {
		return nil, fmt.Errorf("telegram bot token env %s is not set", cfg.Telegram.TokenEnv)
	}

	c := &components{cfg: cfg, logger: logger}
	defer func() { //nolint:contextcheck // cleanup of a partial build must not depend on the caller ctx
		if err != nil {
			c.shutdown()
		}
	}()

	c.store, err = storage.Open(ctx, filepath.Join(cfg.DataDir, "tersewatch.db"), logger)
	if err != nil {
		return nil, fmt.Errorf("open storage: %w", err)
	}

	c.sets, err = buildTargetSets(cfg, getenv, logger)
	if err != nil {
		return nil, err
	}

	apiKey := strings.TrimSpace(getenv(cfg.AI.APIKeyEnv))
	c.aiEnabled = apiKey != ""
	if c.aiEnabled {
		c.aiProbe = func(ctx context.Context) { probeAI(ctx, cfg.AI, apiKey, logger) }
	}
	// NewAnalyzer logs the "AI disabled" line itself when apiKey is empty.
	analyzer, err := ai.NewAnalyzer(cfg.AI, apiKey, ai.WithLogger(logger))
	if err != nil {
		return nil, fmt.Errorf("ai: %w", err)
	}

	hc := &http.Client{Timeout: 60 * time.Second}
	// Built after the analyzer, which reports an invalid extra mask pattern
	// first under its own "ai:" prefix.
	healthMask, err := heartbeatMask(cfg.AI.ExtraMaskPatterns, token)
	if err != nil {
		return nil, fmt.Errorf("self-health mask: %w", err)
	}
	c.telegram = notify.NewTelegram(cfg.Telegram, token, hc, logger,
		notify.WithOutcomeHook(func(err error) { c.health.Record(selfhealth.ComponentTelegram, err) }),
		notify.WithPollOutcomeHook(func(err error) { c.health.Record(selfhealth.ComponentTelegramToken, err) }))
	c.health = newHealthTracker(cfg.Heartbeat.FailAfter, healthMask, logger, c.telegram)
	c.mute = notify.NewMute(time.Now)

	c.reportLoc, err = reportLocation(cfg.Report.Timezone)
	if err != nil {
		return nil, err
	}

	c.engine = rule.NewEngine(cfg.Rules, time.Now)
	c.trendRules = config.TrendRules(cfg.Rules)
	c.manager = incident.NewManager(withIncidentTuning(cfg, incident.Deps{
		Store:        c.store,
		Notifiers:    []domain.Notifier{c.telegram},
		Analyzer:     analyzer,
		Snapshotters: snapshottersOf(c.sets),
		Targets:      cfg.Targets,
		Config:       cfg.Incident, // incl. remind_every (0 = no reminders for long incidents)
		AIDelay:      cfg.AI.Delay.D(),
		Mute:         c.mute,
		Now:          time.Now,
		Logger:       logger,
	}))
	if err := c.manager.Restore(ctx); err != nil {
		logger.Warn("restore open incidents", "err", err)
	}

	status := newStatusTracker(cfg.Targets)
	c.sched = collector.NewScheduler(newSink(healthStore{c.store, c.health}, c.engine, c.manager, status, logger), logger)
	for _, s := range c.sets {
		for _, sc := range s.Collectors {
			c.sched.Add(sc)
		}
	}

	c.bot = bot.New(bot.Deps{
		Updates:        c.telegram,
		Me:             c.telegram,
		Notifier:       c.telegram,
		Store:          c.store,
		Reanalyzer:     c.manager,
		Status:         status.source(c.engine, c.manager),
		Mute:           c.mute,
		Targets:        bot.TargetNames(cfg.Targets),
		Location:       c.reportLoc,
		AllowedChatIDs: bot.ChatIDsFrom(cfg.Telegram),
		AllowedUserIDs: bot.UserIDsFrom(cfg.Telegram),
		Now:            time.Now,
		Logger:         logger,
	})

	if url := getenv(cfg.Heartbeat.URLEnv); cfg.Heartbeat.URLEnv != "" && url != "" {
		c.heartbeat = notify.NewHeartbeat(url, cfg.Heartbeat.Interval.D(), hc, logger,
			notify.WithHealth(c.health.Status), notify.WithMask(healthMask))
	}
	c.warning = warning.New(warning.Deps{
		Store:    c.store,
		Notifier: c.telegram,
		Rules:    c.trendRules,
		Targets:  cfg.Targets,
		Mute:     c.mute,
		Now:      time.Now,
		Logger:   logger,
	})
	return c, nil
}

// snapshottersOf maps each target that can snapshot evidence to its
// Snapshotter.
func snapshottersOf(sets []domain.TargetSet) map[string]domain.Snapshotter {
	m := map[string]domain.Snapshotter{}
	for _, s := range sets {
		if s.Snapshotter != nil {
			m[s.Target] = s.Snapshotter
		}
	}
	return m
}

// run starts every loop and blocks until ctx is cancelled and all loops
// have returned.
func (c *components) run(ctx context.Context) {
	cfg, logger := c.cfg, c.logger
	var wg sync.WaitGroup
	start := func(name string, fn func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(ctx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("component stopped", "component", name, "err", err)
			}
		}()
	}
	start("scheduler", c.sched.Run)
	start("bot", c.bot.Run)
	start("maintenance", func(ctx context.Context) error { return runMaintenance(ctx, c.store, cfg, logger) })
	if c.heartbeat != nil {
		start("heartbeat", c.heartbeat.Run)
	}
	start("warning", c.warning.Run)
	start("selfhealth", c.health.Run)
	if c.aiProbe != nil {
		// Async and bounded: a slow or failing probe never delays alerting.
		start("ai-probe", func(ctx context.Context) error { c.aiProbe(ctx); return nil })
	}
	if cfg.Report.Enabled {
		start("report", func(ctx context.Context) error {
			return notify.RunDaily(ctx, cfg.Report.At, c.reportLoc, func(ctx context.Context) {
				sendReport(ctx, c.store, c.telegram, cfg.Targets, c.trendRules, time.Now().In(c.reportLoc), logger)
			})
		})
	}

	logger.Info("tersewatch started", "version", version, "targets", len(cfg.Targets), "rules", len(cfg.Rules), "ai", c.aiEnabled, "remind_every", cfg.Incident.RemindEvery.D())
	<-ctx.Done()
	logger.Info("shutting down")
	wg.Wait()
}

// shutdown flushes the incident manager, then closes the target sets and
// the store. It is safe on a partially built components value. It uses a
// fresh background context on purpose: the run context is already cancelled.
func (c *components) shutdown() {
	if c.manager != nil {
		sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		if err := c.manager.Shutdown(sctx); err != nil {
			c.logger.Warn("incident manager shutdown", "err", err)
		}
		cancel()
	}
	closeSets(c.sets, c.logger)
	if c.store != nil {
		if err := c.store.Close(); err != nil {
			c.logger.Error("close storage", "err", err)
		}
	}
}

// resultSaver is the part of the store the collector sink uses.
type resultSaver interface {
	SaveResult(ctx context.Context, r domain.CollectResult) error
}

// newSink returns the scheduler sink: persist, update status, evaluate rules
// and hand alert transitions to the incident manager. It is called
// concurrently by the scheduler; each step is isolated so a storage failure
// never blocks alerting.
func newSink(store resultSaver, engine *rule.Engine, manager *incident.Manager, status *statusTracker, logger *slog.Logger) func(context.Context, domain.CollectResult) {
	return func(ctx context.Context, r domain.CollectResult) {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		if err := store.SaveResult(sctx, r); err != nil {
			logger.Warn("save result", "target", r.Target, "err", err)
		}
		cancel()
		status.observe(r)
		for _, ev := range engine.Observe(r) {
			hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handleTimeout)
			if err := manager.Handle(hctx, ev); err != nil {
				logger.Error("handle alert", "rule", ev.Rule, "target", ev.Target, "state", ev.State, "err", err)
			}
			cancel()
		}
	}
}

// maintenanceStore is the part of the store the maintenance loop uses.
type maintenanceStore interface {
	Rollup(ctx context.Context, now time.Time) error
	ApplyRetention(ctx context.Context, now time.Time, r domain.Retention) error
}

func runMaintenance(ctx context.Context, store maintenanceStore, cfg *config.Config, logger *slog.Logger) error {
	return maintenance{}.run(ctx, store, cfg, logger)
}

// maintenance schedules rollup and retention. The zero value uses
// rollupEvery, retentionEvery and a real time.Ticker; tests inject shorter
// intervals or a fake tick source.
type maintenance struct {
	rollupEvery    time.Duration                                    // 0: rollupEvery
	retentionEvery time.Duration                                    // 0: retentionEvery
	newTicker      func(d time.Duration) (<-chan time.Time, func()) // nil: time.NewTicker
}

func (m maintenance) run(ctx context.Context, store maintenanceStore, cfg *config.Config, logger *slog.Logger) error {
	ret := domain.Retention{
		Raw:           cfg.Retention.Raw.D(),
		Rollup5m:      cfg.Retention.Rollup5m.D(),
		Rollup1h:      cfg.Retention.Rollup1h.D(),
		Changes:       cfg.Retention.Changes.D(),
		EvidenceBlobs: cfg.Retention.EvidenceBlobs.D(),
	}
	rollupInterval := m.rollupEvery
	if rollupInterval <= 0 {
		rollupInterval = rollupEvery
	}
	retentionInterval := m.retentionEvery
	if retentionInterval <= 0 {
		retentionInterval = retentionEvery
	}
	newTicker := m.newTicker
	if newTicker == nil {
		newTicker = func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		}
	}
	ticks, stop := newTicker(rollupInterval)
	defer stop()
	lastRetention := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticks:
			// Rollup must run before retention so raw data is never deleted unrolled.
			if err := store.Rollup(ctx, now); err != nil {
				logger.Warn("rollup", "err", err)
				continue
			}
			if now.Sub(lastRetention) >= retentionInterval {
				if err := store.ApplyRetention(ctx, now, ret); err != nil {
					logger.Warn("retention", "err", err)
					continue
				}
				lastRetention = now
			}
		}
	}
}

// reportLocation resolves the morning report timezone once ("" = Local).
// config validation already rejects an unknown zone, so an error here means
// the config was not validated.
func reportLocation(tz string) (*time.Location, error) {
	if tz == "" {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("report timezone %q: %w", tz, err)
	}
	return loc, nil
}

// sendReport builds and sends the morning health report. now is already in
// the report timezone (see reportLocation).
func sendReport(ctx context.Context, store notify.ReportStore, n domain.Notifier, targets []config.Target, trend []config.Rule, now time.Time, logger *slog.Logger) {
	rctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	text, err := notify.BuildReport(rctx, store, targets, trend, now)
	if err != nil {
		logger.Warn("build health report", "err", err)
		return
	}
	if err := n.Send(rctx, domain.AlertMessage{Kind: domain.MsgReport, Text: text}); err != nil {
		logger.Warn("send health report", "err", err)
	}
}
