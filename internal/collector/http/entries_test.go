package httpcollector

import (
	"testing"

	"github.com/Devterse/TerseWatch/internal/config"
)

// Every entry carries the target and tier the scheduler reports failures
// under; they agree with the collector's "<kind>:<target>:<tier>" name.
func TestEntriesCarryTargetAndTier(t *testing.T) {
	ts, err := New(config.Target{Name: "api", HTTP: &config.HTTPTarget{URL: "http://127.0.0.1:1/ping", ActuatorBase: "http://127.0.0.1:1/actuator/"}}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	if len(ts.Collectors) == 0 {
		t.Fatal("no collectors")
	}
	for _, e := range ts.Collectors {
		if e.Target != ts.Target || e.Tier == "" || e.Interval <= 0 || e.Timeout <= 0 {
			t.Fatalf("entry %s: target=%q tier=%q interval=%s timeout=%s", e.Collector.Name(), e.Target, e.Tier, e.Interval, e.Timeout)
		}
		if want := "http:" + e.Target + ":" + string(e.Tier); e.Collector.Name() != want {
			t.Fatalf("name %q, want %q", e.Collector.Name(), want)
		}
	}
}
