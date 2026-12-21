package docker

import (
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
)

// Every entry carries the target and tier the scheduler reports failures
// under; they agree with the collector's "<kind>:<target>:<tier>" name.
func TestEntriesCarryTargetAndTier(t *testing.T) {
	ts := newTargetSet(target("tcp://unused:1"), &fakeEngine{}, config.Intervals{}, options{log: discard(), now: time.Now})
	if len(ts.Collectors) == 0 {
		t.Fatal("no collectors")
	}
	for _, e := range ts.Collectors {
		if e.Target != ts.Target || e.Tier == "" || e.Interval <= 0 || e.Timeout <= 0 {
			t.Fatalf("entry %s: target=%q tier=%q interval=%s timeout=%s", e.Collector.Name(), e.Target, e.Tier, e.Interval, e.Timeout)
		}
		if want := "docker:" + e.Target + ":" + string(e.Tier); e.Collector.Name() != want {
			t.Fatalf("name %q, want %q", e.Collector.Name(), want)
		}
	}
}
