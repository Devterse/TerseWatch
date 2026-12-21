package ai

import (
	"testing"

	"github.com/Devterse/TerseWatch/internal/config"
)

// Test shorthands for the single source of AI defaults.
func defaultInputBudget() int  { return config.DefaultAIConfig().InputTokenBudget }
func defaultOutputBudget() int { return config.DefaultAIConfig().OutputTokenBudget }

// TestWithDefaultsUsesConfigDefaults pins that a hand-built empty AIConfig
// gets exactly the values a loaded config gets (no second copy in ai).
func TestWithDefaultsUsesConfigDefaults(t *testing.T) {
	got := withDefaults(config.AIConfig{})
	d := config.DefaultAIConfig()
	if got.Model != d.Model || got.InputTokenBudget != d.InputTokenBudget || got.OutputTokenBudget != d.OutputTokenBudget ||
		got.Timeout != d.Timeout || got.RatePerHour != d.RatePerHour || got.MaxConcurrent != d.MaxConcurrent {
		t.Fatalf("withDefaults(empty) = %+v, want config.DefaultAIConfig() %+v", got, d)
	}
	cfg, err := config.Parse([]byte("targets:\n  - {name: h, type: host}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AI.Model != d.Model || cfg.AI.InputTokenBudget != d.InputTokenBudget {
		t.Fatalf("loaded config AI defaults %+v differ from DefaultAIConfig %+v", cfg.AI, d)
	}
}
