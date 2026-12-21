// Package ai implements TerseWatch's AI root-cause analysis on top of the
// Claude API (Anthropic Go SDK).
//
// Every analysis goes through one fixed pipeline, with no bypass:
//
//	token-budget truncation -> prompt rendering -> masking (whole payload)
//	-> rate limit / per-incident cap / concurrency / timeout
//	-> Claude call (tool use, report_root_cause) -> parse + citation check
//
// The raw API client is unexported and only reachable through that pipeline.
// Without an API key, NewAnalyzer returns a disabled Analyzer that never touches the
// network and returns Analysis{Disabled: true}.
package ai

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// Defaults of the analyzer itself. The AI config defaults (model, budgets,
// timeout, rate) come from config.DefaultAIConfig, their single source.
const (
	defaultPerIncidentPerHr  = 3
	defaultMaxRetries        = 1
	minInputBudgetForPrompts = 500
)

type options struct {
	baseURL     string
	httpClient  *http.Client
	now         func() time.Time
	logger      *slog.Logger
	maxRetries  int
	perIncident int
	client      claudeClient // test hook (in-package only)
}

// Option customises the analyzer.
type Option func(*options)

// WithBaseURL points the client at another API base URL (e.g. an httptest
// fake Anthropic server).
func WithBaseURL(u string) Option { return func(o *options) { o.baseURL = u } }

// WithHTTPClient sets the HTTP client used for API calls.
func WithHTTPClient(c *http.Client) Option { return func(o *options) { o.httpClient = c } }

// WithClock sets the time source used by the rate limiter.
func WithClock(now func() time.Time) Option { return func(o *options) { o.now = now } }

// WithLogger sets the logger. The API key and the (masked) payload are never
// logged; payload sizes are logged at debug level only.
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithMaxRetries sets the SDK retry count for 429/5xx/connection errors
// (default 1). The overall cfg.Timeout still bounds the whole call.
func WithMaxRetries(n int) Option { return func(o *options) { o.maxRetries = max(n, 0) } }

// WithPerIncidentLimit caps analyses per incident in any rolling hour
// (default 3; 0 disables the per-incident cap). Applies to automatic and
// command-triggered (/incident 42) analyses alike.
func WithPerIncidentLimit(n int) Option { return func(o *options) { o.perIncident = max(n, 0) } }

// NewAnalyzer returns the Analyzer. apiKey == "" yields a disabled analyzer
// (Analysis{Disabled: true}, no network). An invalid regular expression in
// cfg.ExtraMaskPatterns is returned as an error so startup fails instead of
// running without the masking it asked for.
func NewAnalyzer(cfg config.AIConfig, apiKey string, opts ...Option) (domain.Analyzer, error) {
	o := options{now: time.Now, maxRetries: defaultMaxRetries, perIncident: defaultPerIncidentPerHr}
	for _, f := range opts {
		f(&o)
	}
	if o.logger == nil {
		o.logger = slog.New(slog.DiscardHandler)
	}
	if strings.TrimSpace(apiKey) == "" {
		o.logger.Info("AI analysis disabled: no API key (rule-based alerts only)")
		return disabledAnalyzer{}, nil
	}
	masker, err := NewMasker(cfg.ExtraMaskPatterns)
	if err != nil {
		return nil, err
	}
	cfg = withDefaults(cfg)
	cl := o.client
	if cl == nil {
		cl = newSDKClient(apiKey, o.baseURL, o.httpClient, o.maxRetries)
	}
	return &analyzer{
		cfg:     cfg,
		masker:  masker,
		limiter: newLimiter(cfg.RatePerHour, cfg.MaxConcurrent, o.perIncident, o.now),
		client:  cl,
		log:     o.logger,
	}, nil
}

// withDefaults fills zero values from config.DefaultAIConfig. A loaded
// config already has them; this matters for callers that build an AIConfig
// by hand (tests, the startup probe).
func withDefaults(c config.AIConfig) config.AIConfig {
	d := config.DefaultAIConfig()
	if c.Model == "" {
		c.Model = d.Model
	}
	if c.InputTokenBudget <= 0 {
		c.InputTokenBudget = d.InputTokenBudget
	}
	c.InputTokenBudget = max(c.InputTokenBudget, minInputBudgetForPrompts)
	if c.OutputTokenBudget <= 0 {
		c.OutputTokenBudget = d.OutputTokenBudget
	}
	if c.Timeout.D() <= 0 {
		c.Timeout = d.Timeout
	}
	if c.RatePerHour <= 0 {
		c.RatePerHour = d.RatePerHour
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = d.MaxConcurrent
	}
	return c
}

// disabledAnalyzer is used when no API key is configured.
type disabledAnalyzer struct{}

func (disabledAnalyzer) Analyze(context.Context, domain.IncidentContext) (domain.Analysis, error) {
	return domain.Analysis{Disabled: true}, nil
}

type analyzer struct {
	cfg     config.AIConfig
	masker  *Masker
	limiter *limiter
	client  claudeClient
	log     *slog.Logger
}

// prepared is the masked request plus the IDs that were actually sent.
type prepared struct {
	prompt   string
	validIDs map[string]bool
}

// prepare runs truncation, rendering and masking. It is the only producer of
// claudeRequest.UserPrompt.
func (a *analyzer) prepare(inc domain.IncidentContext) prepared {
	br := applyBudget(inc, a.cfg.InputTokenBudget)
	ids := make(map[string]bool, len(br.ctx.Evidence))
	for _, it := range br.ctx.Evidence {
		if it.ID != "" {
			ids[strings.ToUpper(it.ID)] = true
		}
	}
	return prepared{prompt: a.masker.Mask(buildUserPrompt(br)), validIDs: ids}
}

// Analyze implements domain.Analyzer.
func (a *analyzer) Analyze(ctx context.Context, inc domain.IncidentContext) (domain.Analysis, error) {
	id := inc.Incident.ID
	if err := ctx.Err(); err != nil {
		return domain.Analysis{}, fmt.Errorf("ai: analyze incident #%d: %w", id, err)
	}
	p := a.prepare(inc)

	callCtx, cancel := context.WithTimeout(ctx, a.cfg.Timeout.D())
	defer cancel()
	// Take the concurrency slot first so a request that times out waiting for
	// a slot (ErrBusy) does not spend a rate-limit token.
	release, err := a.limiter.acquire(callCtx)
	if err != nil {
		a.log.Warn("AI analysis skipped", "incident", id, "reason", err.Error())
		return domain.Analysis{}, err
	}
	defer release()
	if err := a.limiter.allow(id); err != nil {
		a.log.Warn("AI analysis skipped", "incident", id, "reason", err.Error())
		return domain.Analysis{}, err
	}

	a.log.Debug("AI analysis request", "incident", id, "model", a.cfg.Model,
		"prompt_tokens_est", estimateTokens(p.prompt), "evidence_sent", len(p.validIDs))
	start := time.Now()
	reply, err := a.client.create(callCtx, claudeRequest{
		Model:      a.cfg.Model,
		MaxTokens:  a.cfg.OutputTokenBudget,
		UserPrompt: p.prompt,
	})
	elapsed := time.Since(start)
	if err != nil {
		if status, hint, ok := AuthFailure(err); ok {
			// A bad key or model fails every analysis: make it visible.
			a.log.Error("AI analysis failed", "incident", id, "model", a.cfg.Model, "status", status,
				"hint", hint, "duration", elapsed, "err", err.Error())
		} else {
			a.log.Warn("AI analysis failed", "incident", id, "model", a.cfg.Model, "duration", elapsed, "err", err.Error())
		}
		return domain.Analysis{}, fmt.Errorf("ai: analyze incident #%d: %w", id, err)
	}
	res := parseReply(reply, p.validIDs)
	a.log.Info("AI call", "incident", id, "model", a.cfg.Model, "input_tokens", reply.InputTokens,
		"output_tokens", reply.OutputTokens, "stop_reason", reply.StopReason, "duration", elapsed,
		"structured", res.Structured, "citations", len(res.Citations))
	return res, nil
}
