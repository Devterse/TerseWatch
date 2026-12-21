package main

import (
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/incident"
)

// withIncidentTuning sets the incident manager's config-derived limits: the
// automatic AI analysis is bounded by ai.timeout (not a fixed 90s), and the
// rules and collection intervals size the re-confirmation window after a
// restart (incident.RestoreGraceFor), so a long `for` rule firing across a
// restart is neither falsely recovered nor split.
func withIncidentTuning(cfg *config.Config, d incident.Deps) incident.Deps {
	d.AnalyzeTimeout = cfg.AI.Timeout.D()
	d.Rules = cfg.Rules
	d.Intervals = cfg.Intervals
	return d
}
