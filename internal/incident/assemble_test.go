package incident

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func evidenceIDs(ev []domain.EvidenceItem) []string {
	out := make([]string, len(ev))
	for i, e := range ev {
		out[i] = e.ID
	}
	return out
}

func TestAssembleEvidenceOrderAndIDs(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	inc := domain.Incident{
		ID: 7, RootCause: "main-db", Impacted: []string{"terselog"},
		Alerts: []domain.AlertEvent{
			{Rule: "target_down", Target: "main-db", Signal: "down", Metric: domain.MetricUp, Message: "main-db down"},
			{Rule: "http_p95", Target: "terselog", Metric: "http.p95", Value: 1.8, Threshold: 1, Op: ">"},
		},
	}
	topo := []domain.TopologyEdge{{From: "terselog", To: "main-db"}}
	c := collected{
		snaps: map[string][]domain.EvidenceItem{
			"terselog": {{Kind: domain.EvidenceQuery, Target: "terselog", Summary: "q", Priority: domain.PriorityLockOrQ}},
			"main-db":  {{Kind: domain.EvidenceLock, Target: "main-db", Summary: "lock", Priority: domain.PriorityLockOrQ}},
		},
		changes:   []domain.ChangeEvent{{Target: "terselog", Kind: domain.ChangeDeploy, At: now.Add(-2 * time.Hour), Detail: map[string]string{"version": "v1.4.2"}}},
		baselines: []domain.Baseline{{Target: "terselog", Metric: "http.p95", Current: 1.8, Unit: "s"}},
		similar:   []domain.SimilarIncident{{IncidentID: 31, StartedAt: now.Add(-48 * time.Hour), Resolution: "풀 20→40"}},
		windows:   []domain.EvidenceItem{{Kind: domain.EvidenceMetric, Target: "terselog", Summary: "window", Priority: domain.PriorityBaseline}},
		logs: map[string][]domain.EvidenceItem{
			"terselog": {{Kind: domain.EvidenceLog, Target: "terselog", Summary: "log-app", Priority: domain.PriorityLog}},
			"main-db":  {{Kind: domain.EvidenceLog, Target: "main-db", Summary: "log-db", Priority: domain.PriorityLog}},
		},
	}
	ev, snaps := assembleEvidence(inc, topo, []string{"main-db", "terselog"}, c, now)

	var kinds []string
	for _, e := range ev {
		kinds = append(kinds, string(e.Kind)+":"+e.Target)
	}
	want := []string{
		"rule:main-db", "rule:terselog", "topology:main-db", // PriorityRule, alert order
		"change:terselog",
		"baseline:terselog", "metric:terselog",
		"similar_incident:main-db",
		"lock:main-db", "query:terselog", // snapshots in involved order
		"log:main-db", "log:terselog", // logs in involved order
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("order:\n got %v\nwant %v", kinds, want)
	}
	for i, id := range evidenceIDs(ev) {
		if id != fmt.Sprintf("E%d", i+1) {
			t.Fatalf("ids = %v", evidenceIDs(ev))
		}
	}
	if s := ev[0].Summary; !strings.Contains(s, "응답 없음") || !strings.HasSuffix(s, " — main-db down") {
		t.Errorf("rule summary = %q", s)
	}
	if s := ev[2].Summary; s != "root cause: main-db / impact: terselog; depends_on: terselog→main-db" {
		t.Errorf("topology summary = %q", s)
	}
	if s := ev[3].Summary; s != "terselog 배포 v1.4.2 (2026-12-19T08:00:00Z, 2h 전)" {
		t.Errorf("change summary = %q", s)
	}
	if s := ev[6].Summary; !strings.HasPrefix(s, "#31과 비슷함") || !strings.HasSuffix(s, "(2026-12-17 10:00)") {
		t.Errorf("similar summary = %q", s)
	}
	if len(snaps) != 2 || snaps["main-db"][0].ID != "" || snaps["main-db"][0].Summary != "lock" {
		t.Errorf("reusable snaps = %+v", snaps)
	}
}

func TestAssembleEvidenceSkipsFailedSnapshotsForReuse(t *testing.T) {
	c := collected{snaps: map[string][]domain.EvidenceItem{
		"main-db": {snapErrItem("main-db", "시간 초과")},
		"ghost":   {{Kind: domain.EvidenceLock, Summary: "not involved"}},
	}}
	inc := domain.Incident{RootCause: "main-db"}
	ev, snaps := assembleEvidence(inc, nil, []string{"main-db"}, c, time.Time{})
	if len(ev) != 1 || ev[0].Kind != EvidenceSnapshotError || ev[0].ID != "E1" {
		t.Fatalf("evidence = %+v", ev)
	}
	if len(snaps) != 0 {
		t.Errorf("failed snapshot must not be reused: %+v", snaps)
	}
}

func TestAssembleEvidenceEmpty(t *testing.T) {
	ev, snaps := assembleEvidence(domain.Incident{RootCause: "x"}, nil, []string{"x"}, collected{}, time.Time{})
	if len(ev) != 0 || len(snaps) != 0 {
		t.Fatalf("ev=%+v snaps=%+v", ev, snaps)
	}
}

func TestSeriesKeyUsesFormatLabels(t *testing.T) {
	a := seriesKey("host", "disk.used_percent", map[string]string{"path": "/", "dev": "sda"})
	if a != "host\x00disk.used_percent\x00{dev=sda,path=/}" {
		t.Errorf("seriesKey = %q", a)
	}
	if seriesKey("host", "m", nil) != seriesKey("host", "m", map[string]string{}) {
		t.Error("nil and empty labels must be the same series")
	}
}

// TestRunPassesCoalesces: triggers during a pass cause exactly one more pass;
// a refused prepare stops the loop and leaves the passState idle.
func TestRunPassesCoalesces(t *testing.T) {
	m := NewManager(Deps{})
	var p passState
	m.mu.Lock()
	if !p.start() {
		t.Fatal("first start must win")
	}
	m.mu.Unlock()
	passes := 0
	ran := runPasses(m, &p, func() (int, bool) { return passes, true }, func(int) {
		passes++
		if passes == 1 {
			m.mu.Lock()
			p.start() // two triggers during the pass...
			p.touch()
			m.mu.Unlock()
		}
	})
	if !ran || passes != 2 || p.running || p.dirty {
		t.Fatalf("ran=%v passes=%d state=%+v (want 2 passes, idle)", ran, passes, p)
	}

	m.mu.Lock()
	p.start()
	m.mu.Unlock()
	ran = runPasses(m, &p, func() (int, bool) { return 0, false }, func(int) { t.Fatal("must not run") })
	if ran || p.running {
		t.Fatalf("refused pass: ran=%v state=%+v", ran, p)
	}
	p.touch()
	if p.dirty {
		t.Error("touch on an idle passState must not record a trigger")
	}
}
