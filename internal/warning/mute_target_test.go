package warning

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// A per-target mute silences that target's early warnings only.
func TestTargetMuteSuppressesWarning(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.mute.MuteTarget("other", time.Hour)
	ctx := context.Background()
	f.chk.Check(ctx)
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("other target muted: sent %d, want 1", n)
	}

	g := newFixture([]config.Rule{diskRule()}, "host")
	g.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	g.mute.MuteTarget("host", 30*time.Minute)
	g.chk.Check(ctx)
	if n := len(g.note.sent()); n != 0 || g.store.setCalls != 0 {
		t.Fatalf("muted target: sent %d, marks %d", n, g.store.setCalls)
	}
	g.clk.add(31 * time.Minute) // target mute expired
	g.chk.Check(ctx)
	if msgs := g.note.sent(); len(msgs) != 1 || !strings.Contains(msgs[0].Text, "host") {
		t.Fatalf("after expiry: %+v", msgs)
	}
}
