package change

import (
	"path/filepath"
	"testing"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// The change collectors report under the reserved change target; their
// names ("change:mtime:metrics", "change:deploy:stream") stay as they were.
func TestEntriesCarryTargetAndTier(t *testing.T) {
	dir := t.TempDir()
	ts, err := New(config.ChangeConfig{
		DeployMarkerFile: filepath.Join(dir, "deploys.jsonl"),
		WatchFiles:       []config.WatchedFile{{Target: "terselog", Path: filepath.Join(dir, "app.yml")}},
	}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	want := map[string]domain.Tier{"change:mtime:metrics": domain.TierMetrics, "change:deploy:stream": domain.TierStream}
	for _, e := range ts.Collectors {
		if e.Target != TargetName || e.Tier != want[e.Collector.Name()] {
			t.Fatalf("entry %s: target=%q tier=%q", e.Collector.Name(), e.Target, e.Tier)
		}
	}
}
