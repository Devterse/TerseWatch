package incident

import (
	"reflect"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// testDep is the depends_on graph of testTargets plus a deeper chain:
// terselog-log → terselog → {main-db, cache}; admin → main-db;
// main-db → storage → disk.
var testDep = map[string][]string{
	"terselog":     {"main-db", "cache"},
	"terselog-log": {"terselog"},
	"admin":        {"main-db"},
	"main-db":      {"storage"},
	"storage":      {"disk"},
}

func TestDependsOn(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"terselog", "main-db", true},
		{"terselog-log", "disk", true}, // transitive, three hops
		{"main-db", "terselog", false}, // direction matters
		{"cache", "main-db", false},
		{"main-db", "main-db", false}, // no self edge
		{"ghost", "main-db", false},   // unknown target
		{"terselog", "ghost", false},
	}
	for _, c := range cases {
		if got := dependsOn(testDep, c.a, c.b); got != c.want {
			t.Errorf("dependsOn(%s, %s) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
	// Diamond: a reaches d twice; the walk must still terminate.
	diamond := map[string][]string{"a": {"b", "c"}, "b": {"d"}, "c": {"d"}}
	if dependsOn(diamond, "a", "x") || !dependsOn(diamond, "a", "d") {
		t.Error("diamond walk")
	}
}

func TestDecideFiring(t *testing.T) {
	inc := func(root string, impacted ...string) firingView {
		return firingView{root: root, impacted: impacted}
	}
	withAlert := func(v firingView) firingView { v.hasAlert = true; return v }

	cases := []struct {
		name   string
		views  []firingView
		target string
		want   firingDecision
	}{
		{
			name:   "no open incident opens",
			target: "main-db",
			want:   firingDecision{kind: firingOpen},
		},
		{
			// A recovered incident is no longer open, so it is not a view:
			// the same alert firing again opens a new incident.
			name:   "recovered then refired opens",
			views:  nil,
			target: "main-db",
			want:   firingDecision{kind: firingOpen},
		},
		{
			name:   "unrelated target opens",
			views:  []firingView{inc("main-db", "terselog")},
			target: "cache",
			want:   firingDecision{kind: firingOpen},
		},
		{
			name:   "unknown target opens",
			views:  []firingView{inc("main-db", "terselog")},
			target: "ghost",
			want:   firingDecision{kind: firingOpen},
		},
		{
			name:   "unknown target already root attaches to its incident",
			views:  []firingView{inc("main-db"), inc("ghost")},
			target: "ghost",
			want:   firingDecision{kind: firingAttachRoot, incident: 1},
		},
		{
			name:   "duplicate alert refreshes",
			views:  []firingView{inc("cache"), withAlert(inc("main-db", "terselog"))},
			target: "terselog",
			want:   firingDecision{kind: firingDuplicate, incident: 1},
		},
		{
			// hasAlert wins even when an earlier incident would attach.
			name:   "duplicate beats attach",
			views:  []firingView{inc("main-db"), withAlert(inc("terselog"))},
			target: "terselog",
			want:   firingDecision{kind: firingDuplicate, incident: 1},
		},
		{
			name:   "duplicate on root",
			views:  []firingView{withAlert(inc("main-db", "terselog"))},
			target: "main-db",
			want:   firingDecision{kind: firingDuplicate, incident: 0},
		},
		{
			name:   "other rule on the root attaches as root",
			views:  []firingView{inc("cache"), inc("main-db", "terselog")},
			target: "main-db",
			want:   firingDecision{kind: firingAttachRoot, incident: 1},
		},
		{
			name:   "other rule on an impacted target is no new member",
			views:  []firingView{inc("main-db", "terselog")},
			target: "terselog",
			want:   firingDecision{kind: firingAttachImpact, incident: 0},
		},
		{
			name:   "dependent of the root becomes impact",
			views:  []firingView{inc("main-db")},
			target: "terselog",
			want:   firingDecision{kind: firingAttachImpact, incident: 0, newMember: true},
		},
		{
			name:   "transitive dependent of an impacted member becomes impact",
			views:  []firingView{inc("cache", "terselog")},
			target: "terselog-log",
			want:   firingDecision{kind: firingAttachImpact, incident: 0, newMember: true},
		},
		{
			name:   "first matching incident in lid order wins",
			views:  []firingView{inc("cache"), inc("main-db"), inc("terselog")},
			target: "terselog-log",
			want:   firingDecision{kind: firingAttachImpact, incident: 0, newMember: true},
		},
		{
			// admin's incident would re-root to main-db, but attaching to
			// the main-db incident takes precedence.
			name:   "attach beats reroot",
			views:  []firingView{inc("admin"), inc("storage")},
			target: "main-db",
			want:   firingDecision{kind: firingAttachImpact, incident: 1, newMember: true},
		},
		{
			name:   "attach found after a reroot candidate still wins",
			views:  []firingView{inc("terselog"), inc("main-db", "admin")},
			target: "main-db",
			want:   firingDecision{kind: firingAttachRoot, incident: 1},
		},
		{
			name:   "deeper dependency re-roots",
			views:  []firingView{inc("terselog")},
			target: "main-db",
			want:   firingDecision{kind: firingReroot, reroot: []int{0}},
		},
		{
			name:   "re-root chain: transitive dependency re-roots",
			views:  []firingView{inc("main-db", "terselog", "terselog-log")},
			target: "disk",
			want:   firingDecision{kind: firingReroot, reroot: []int{0}},
		},
		{
			name:   "re-root merges every incident whose root depends on target, in lid order",
			views:  []firingView{inc("terselog", "terselog-log"), inc("cache"), inc("admin")},
			target: "main-db",
			want:   firingDecision{kind: firingReroot, reroot: []int{0, 2}},
		},
		{
			// An impacted member depending on target does not re-root:
			// only the root is compared.
			name:   "impacted member depending on target does not re-root",
			views:  []firingView{inc("cache", "terselog")},
			target: "main-db",
			want:   firingDecision{kind: firingOpen},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := decideFiring(c.views, c.target, testDep); !reflect.DeepEqual(got, c.want) {
				t.Errorf("decideFiring = %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestFiringAfterMergeAndRecovery checks the executor feeds decideFiring
// only open incidents: a merged incident is gone (its alerts refire as
// duplicates of the survivor) and a recovered one refires as a new incident.
func TestFiringAfterMergeAndRecovery(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil })
	mustHandle(t, e.m, fire("terselog", "target_down"))
	mustHandle(t, e.m, fire("admin", "target_down"))
	mustHandle(t, e.m, fire("main-db", "target_down")) // merges #2 into #1

	mustHandle(t, e.m, fire("admin", "target_down")) // duplicate in #1
	mustHandle(t, e.m, fire("admin", "slow"))        // attach to #1
	mustHandle(t, e.m, fire("cache", "target_down")) // terselog depends on cache, but it is impacted: opens #3
	if open := e.m.OpenIncidents(); len(open) != 2 {
		t.Fatalf("open = %d, want 2", len(open))
	}
	one := e.store.incident(1)
	if one.RootCause != "main-db" || len(one.Alerts) != 4 {
		t.Fatalf("#1 = %+v", one)
	}
	if three := e.store.incident(3); three.RootCause != "cache" {
		t.Fatalf("#3 = %+v", three)
	}

	mustHandle(t, e.m, resolve("cache", "target_down", t0.Add(time.Minute)))
	mustHandle(t, e.m, fire("cache", "target_down"))
	if four := e.store.incident(4); four.RootCause != "cache" || four.Status != domain.IncidentOpen {
		t.Fatalf("refire after recovery must open #4: %+v", four)
	}
}
