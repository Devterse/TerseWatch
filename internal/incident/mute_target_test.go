package incident

import (
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// Per-target mute (F4): an incident is silenced when its ROOT CAUSE target
// is muted; a muted impact-only target does not silence it.
func TestTargetMuteSuppressionMatrix(t *testing.T) {
	for _, c := range []struct {
		name   string
		muted  string // target muted for 1h ("" = global)
		silent bool
	}{
		{"global", "", true},
		{"root muted", "main-db", true},
		{"impact muted", "terselog", false},
		{"unrelated muted", "cache", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, nil)
			if c.muted == "" {
				e.mute.MuteFor(time.Hour)
			} else {
				e.mute.MuteTarget(c.muted, time.Hour)
			}
			mustHandle(t, e.m, fire("main-db", "target_down"))
			mustHandle(t, e.m, fire("terselog", "target_down")) // impact of main-db
			inc := e.store.incident(1)
			if inc.ID != 1 || inc.RootCause != "main-db" || e.store.saveCtxN == 0 {
				t.Fatalf("incident must be recorded either way: %+v", inc)
			}
			mustHandle(t, e.m, resolve("terselog", "target_down", t0.Add(time.Minute)))
			mustHandle(t, e.m, resolve("main-db", "target_down", t0.Add(2*time.Minute)))
			if e.store.incident(1).Status != domain.IncidentResolved {
				t.Fatal("incident must resolve")
			}
			var first, recovery int
			for _, s := range e.tg.Sends() {
				switch s.Kind {
				case domain.MsgIncident:
					first++
				case domain.MsgRecovery:
					recovery++
				}
			}
			if c.silent {
				if len(e.tg.Sends()) != 0 || len(e.ai.Calls()) != 0 {
					t.Fatalf("muted root: nothing may be sent or analysed, sends=%+v", e.tg.Sends())
				}
				return
			}
			if first != 1 || recovery != 1 {
				t.Fatalf("unmuted root: want 1 first alert + 1 recovery, got %d + %d (%+v)", first, recovery, e.tg.Sends())
			}
		})
	}
}
