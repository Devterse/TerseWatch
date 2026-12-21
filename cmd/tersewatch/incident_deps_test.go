package main

import (
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/incident"
)

func TestWithIncidentTuning(t *testing.T) {
	cfg, err := config.Parse([]byte(`
telegram:
  chat_ids: [-100]
ai:
  timeout: 45s
targets:
  - name: main-db
    type: host
rules:
  - name: disk_full
    target: main-db
    metric: disk.used_percent
    op: ">"
    value: 90
    for: 15m
`))
	if err != nil {
		t.Fatal(err)
	}
	d := withIncidentTuning(cfg, incident.Deps{})
	if d.AnalyzeTimeout != 45*time.Second {
		t.Errorf("AnalyzeTimeout = %v, want ai.timeout 45s", d.AnalyzeTimeout)
	}
	if got, want := incident.RestoreGraceFor(d.Rules, d.Intervals), 15*time.Minute+2*cfg.Intervals.Heavy.D(); got < want {
		t.Errorf("restore grace = %v, want at least for + 2×heavy interval (%v)", got, want)
	}
}
