package incident

import (
	"context"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

func defaultIntervals() config.Intervals {
	return config.Intervals{
		Liveness: config.Duration(10 * time.Second), Metrics: config.Duration(15 * time.Second),
		Heavy: config.Duration(5 * time.Minute), Stream: config.Duration(2 * time.Second),
		Timeout: config.Duration(5 * time.Second),
	}
}

func TestRestoreGraceFor(t *testing.T) {
	iv := defaultIntervals()
	cases := []struct {
		name  string
		rules []config.Rule
		want  time.Duration
	}{
		{"no rules: two heavy intervals", nil, 2*5*time.Minute + 5*time.Second + time.Minute},
		{"short for", []config.Rule{{Name: "a", For: config.Duration(time.Minute)}}, time.Minute + 2*5*time.Minute + 5*time.Second + time.Minute},
		{"for 15m", []config.Rule{{Name: "a", For: config.Duration(2 * time.Minute)}, {Name: "b", For: config.Duration(15 * time.Minute)}},
			15*time.Minute + 2*5*time.Minute + 5*time.Second + time.Minute},
		{"trend rules ignored", []config.Rule{{Name: "t", Kind: config.RuleKindTrend, For: config.Duration(time.Hour)}}, 2*5*time.Minute + 5*time.Second + time.Minute},
	}
	for _, c := range cases {
		if got := RestoreGraceFor(c.rules, iv); got != c.want {
			t.Errorf("%s: RestoreGraceFor = %v, want %v", c.name, got, c.want)
		}
	}
	if got := RestoreGraceFor(nil, config.Intervals{}); got != 10*time.Minute {
		t.Errorf("floor: RestoreGraceFor = %v, want 10m", got)
	}
	if got := NewManager(Deps{}).d.RestoreGrace; got != 10*time.Minute {
		t.Errorf("zero Deps: RestoreGrace = %v, want the 10m floor", got)
	}
}

// B8 / A2-B2: a restart during an incident whose rule has `for: 15m` must
// neither send a false recovery nor split the incident. The new engine
// re-fires the alert at the latest one heavy interval (first observation),
// plus `for`, plus one more interval after the restart; the grace derived at
// construction outlasts that.
func TestRestartMidIncidentLongForNoFalseRecovery(t *testing.T) {
	rules := []config.Rule{{Name: "disk_full", Target: "main-db", Metric: "disk.used_percent", Op: ">", Value: 90, For: config.Duration(15 * time.Minute)}}
	diskFire := func(at time.Time) domain.AlertEvent {
		return domain.AlertEvent{State: domain.AlertFiring, Rule: "disk_full", Target: "main-db", Signal: "threshold",
			Metric: "disk.used_percent", Value: 95, Threshold: 90, Op: ">", Severity: domain.SeverityCritical, Since: at, At: at}
	}
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, diskFire(t0))
	_ = e.m.Shutdown(context.Background())

	restart := t0.Add(time.Hour)
	now := restart
	m2 := NewManager(Deps{
		Store: e.store, Notifiers: []domain.Notifier{e.tg}, Targets: testTargets(),
		Rules: rules, Intervals: defaultIntervals(),
		Now: func() time.Time { return now },
	})
	defer m2.Shutdown(context.Background())
	if err := m2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	refire := restart.Add(5*time.Minute + 15*time.Minute + 5*time.Minute) // worst case
	if grace := m2.d.RestoreGrace; !restart.Add(grace).After(refire) {
		t.Fatalf("RestoreGrace = %v: the grace ends before the engine can re-fire a `for: 15m` rule (%v after restart)", grace, refire.Sub(restart))
	}

	// What happens in order: the engine re-fires, then the grace ends.
	now = refire
	mustHandle(t, m2, diskFire(refire))
	m2.ReconcileRestored(context.Background())
	m2.Wait()

	if n := len(recoveries(e.tg)); n != 0 {
		t.Fatalf("false recovery after restart: %+v", recoveries(e.tg))
	}
	if inc := e.store.incident(1); inc.Status != domain.IncidentOpen {
		t.Fatalf("incident #1 must stay open: %+v", inc)
	}
	if n := len(kinds(e.tg.Sends(), domain.MsgIncident)); n != 1 {
		t.Fatalf("split incident: %d first alerts, want 1", n)
	}
	if open := m2.OpenIncidents(); len(open) != 1 || open[0].ID != 1 {
		t.Fatalf("open incidents = %+v, want only #1", open)
	}
}
