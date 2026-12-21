package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/Devterse/TerseWatch/internal/ai"
	"github.com/Devterse/TerseWatch/internal/config"
)

// aiProbeTimeout bounds the startup key/model check.
const aiProbeTimeout = 15 * time.Second

// probeAI checks the Claude API key and model once at startup. It never
// fails startup and never blocks alerts (the daemon runs it in its own
// goroutine): a rejected key or unknown model (401/403/404) is logged at
// Error with a hint, other failures at Warn, since they may be transient.
func probeAI(ctx context.Context, cfg config.AIConfig, apiKey string, logger *slog.Logger, opts ...ai.Option) {
	ctx, cancel := context.WithTimeout(ctx, aiProbeTimeout)
	defer cancel()
	err := ai.Probe(ctx, cfg, apiKey, opts...)
	if err == nil {
		logger.Info("AI key and model check OK", "model", cfg.Model)
		return
	}
	if status, hint, ok := ai.AuthFailure(err); ok {
		logger.Error("AI key or model rejected: AI analysis will fail until fixed", "model", cfg.Model,
			"status", status, "hint", hint, "err", err.Error())
		return
	}
	logger.Warn("AI key and model check failed", "model", cfg.Model, "err", err.Error())
}
