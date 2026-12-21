package notify

import (
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestSuppressesForMatrix(t *testing.T) {
	scoped := []domain.MessageKind{domain.MsgIncident, domain.MsgRecovery, domain.MsgReminder, domain.MsgWarning}
	never := []domain.MessageKind{domain.MsgReply, domain.MsgAnalysis, domain.MsgReport}
	cases := []struct {
		name   string
		setup  func(m *Mute)
		root   string
		expect bool
	}{
		{"nothing muted", func(*Mute) {}, "main-db", false},
		{"global", func(m *Mute) { m.MuteFor(time.Hour) }, "main-db", true},
		{"root muted", func(m *Mute) { m.MuteTarget("main-db", time.Hour) }, "main-db", true},
		{"impact only muted", func(m *Mute) { m.MuteTarget("terselog", time.Hour) }, "main-db", false},
		{"global and other target", func(m *Mute) { m.MuteFor(time.Hour); m.MuteTarget("cache", time.Hour) }, "main-db", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clk := &fakeClock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
			m := NewMute(clk.Now)
			c.setup(m)
			for _, k := range scoped {
				if got := m.SuppressesFor(k, c.root); got != c.expect {
					t.Errorf("SuppressesFor(%s, %s) = %v, want %v", k, c.root, got, c.expect)
				}
			}
			for _, k := range never {
				if m.SuppressesFor(k, c.root) {
					t.Errorf("%s must never be suppressed", k)
				}
			}
		})
	}
}

func TestTargetMuteExpiryAndPrune(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	m := NewMute(clk.Now)
	u1 := m.MuteTarget("main-db", 30*time.Minute)
	m.MuteTarget("cache", 2*time.Hour)
	if muted, until := m.TargetMuted("main-db"); !muted || !until.Equal(u1) {
		t.Fatalf("main-db muted=%v until=%v", muted, until)
	}
	if muted, _ := m.Muted(); muted {
		t.Fatal("a target mute must not turn on the global mute")
	}
	clk.Add(30 * time.Minute)
	if muted, _ := m.TargetMuted("main-db"); muted {
		t.Fatal("main-db mute must expire")
	}
	if _, ok := m.targets["main-db"]; ok {
		t.Error("expired mute must be pruned on lookup")
	}
	m.MuteTarget("redis", time.Minute)
	clk.Add(time.Minute)
	act := m.Active()
	if len(act) != 1 || act[0].Target != "cache" {
		t.Fatalf("Active = %+v", act)
	}
	if len(m.targets) != 1 {
		t.Errorf("Active must prune expired mutes: %v", m.targets)
	}
	if m.SuppressesFor(domain.MsgIncident, "main-db") {
		t.Error("expired target mute must not suppress")
	}
}

func TestActiveOrderAndUnmuteForms(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	m := NewMute(clk.Now)
	m.MuteTarget("main-db", time.Hour)
	m.MuteTarget("cache", time.Hour)
	g := m.MuteFor(time.Hour)
	// Re-muting a target replaces its expiry.
	u := m.MuteTarget("main-db", 3*time.Hour)
	act := m.Active()
	if len(act) != 3 || act[0] != (MuteEntry{Until: g}) || act[1].Target != "cache" || act[2] != (MuteEntry{Target: "main-db", Until: u}) {
		t.Fatalf("Active = %+v", act)
	}
	if !m.UnmuteTarget("main-db") || m.UnmuteTarget("main-db") || m.UnmuteTarget("nope") {
		t.Error("UnmuteTarget must report whether the target was muted")
	}
	if muted, _ := m.Muted(); !muted {
		t.Error("UnmuteTarget must keep the global mute")
	}
	m.Unmute()
	if len(m.Active()) != 0 || m.SuppressesFor(domain.MsgIncident, "cache") {
		t.Error("Unmute must clear the global and every target mute")
	}
	m.MuteTarget("x", time.Minute)
	clk.Add(2 * time.Minute)
	if m.UnmuteTarget("x") {
		t.Error("an expired mute counts as not muted")
	}

	var nilMute *Mute
	if nilMute.Active() != nil || nilMute.SuppressesFor(domain.MsgIncident, "x") {
		t.Error("nil mute is never muted")
	}
	if muted, _ := nilMute.TargetMuted("x"); muted {
		t.Error("nil mute is never muted")
	}
}

func TestNilMuteIsSafe(t *testing.T) {
	var m *Mute
	if u := m.MuteFor(time.Hour); !u.IsZero() {
		t.Errorf("MuteFor on nil = %v", u)
	}
	if u := m.MuteTarget("main-db", time.Hour); !u.IsZero() {
		t.Errorf("MuteTarget on nil = %v", u)
	}
	if m.UnmuteTarget("main-db") {
		t.Error("UnmuteTarget on nil reported muted")
	}
	m.Unmute()
	if muted, _ := m.Muted(); muted {
		t.Error("nil Mute must never be muted")
	}
	if muted, _ := m.TargetMuted("main-db"); muted {
		t.Error("nil Mute must never mute a target")
	}
	if len(m.Active()) != 0 || m.Suppresses(domain.MsgIncident) || m.SuppressesFor(domain.MsgIncident, "main-db") {
		t.Error("nil Mute must not suppress anything")
	}
}
