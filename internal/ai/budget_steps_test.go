package ai

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestBudgetTiersAscending(t *testing.T) {
	for i := 1; i < len(budgetTiers); i++ {
		if budgetTiers[i].priority <= budgetTiers[i-1].priority {
			t.Fatalf("tier %q (%d) not after %q (%d)", budgetTiers[i].name, budgetTiers[i].priority,
				budgetTiers[i-1].name, budgetTiers[i-1].priority)
		}
	}
	if budgetTiers[0].priority != domain.PriorityRule || budgetTiers[len(budgetTiers)-1].priority != domain.PriorityOther {
		t.Fatal("tier ladder must span PriorityRule..PriorityOther")
	}
}

func TestTierIndex(t *testing.T) {
	cases := map[int]int{-5: 0, domain.PriorityRule: 0, 9: 0, domain.PriorityChange: 1, domain.PriorityBaseline: 2,
		domain.PrioritySimilar: 3, domain.PriorityLockOrQ: 4, 45: 4, domain.PriorityLog: 5, domain.PriorityOther: 6, 999: 6}
	for p, want := range cases {
		if got := tierIndex(p); got != want {
			t.Errorf("tierIndex(%d) = %d, want %d", p, got, want)
		}
	}
}

func bi(id string, kind domain.EvidenceKind, prio, pos int, summary string) budgetItem {
	return budgetItem{item: domain.EvidenceItem{ID: id, Kind: kind, Priority: prio, Summary: summary}, pos: pos}
}

func budgetIDs(items []budgetItem) string {
	s := make([]string, len(items))
	for i, x := range items {
		s[i] = x.item.ID
	}
	return strings.Join(s, ",")
}

func TestSplitTiers(t *testing.T) {
	in := []budgetItem{
		bi("a", domain.EvidenceLog, 50, 0, ""), bi("b", domain.EvidenceRule, 5, 1, ""),
		bi("c", domain.EvidenceChange, 10, 2, ""), bi("d", domain.EvidenceRule, 0, 3, ""),
		bi("e", domain.EvidenceLog, 50, 4, ""), bi("f", "x", 100, 5, ""), bi("g", "x", -3, 6, ""),
	}
	tiers := splitTiers(in)
	if len(tiers) != len(budgetTiers) {
		t.Fatalf("%d tiers", len(tiers))
	}
	want := []string{"g,d,b", "c", "", "", "", "a,e", "f"}
	var flat []budgetItem
	for i, tier := range tiers {
		if got := budgetIDs(tier); got != want[i] {
			t.Errorf("tier %d (%s) = %q, want %q", i, budgetTiers[i].name, got, want[i])
		}
		flat = append(flat, tier...)
	}
	if got := budgetIDs(flat); got != "g,d,b,c,a,e,f" {
		t.Errorf("concatenation %q is not a stable sort by priority", got)
	}
}

func TestCapHeader(t *testing.T) {
	ic := domain.IncidentContext{}
	ic.Incident.Summary = strings.Repeat("가", maxIncidentRunes+50)
	for i := range maxAlertLines + 3 {
		ic.Incident.Alerts = append(ic.Incident.Alerts, domain.AlertEvent{Rule: fmt.Sprint(i), Message: strings.Repeat("m", 300)})
	}
	for i := range maxTopologyEdges + 4 {
		ic.Topology = append(ic.Topology, domain.TopologyEdge{From: fmt.Sprint(i), To: "db"})
	}
	ic.Evidence = []domain.EvidenceItem{{ID: "E1"}}
	omitted := map[domain.EvidenceKind]int{}
	out := capHeader(ic, omitted)
	if n := len([]rune(out.Incident.Summary)); n > maxIncidentRunes {
		t.Errorf("summary %d runes", n)
	}
	if len(out.Incident.Alerts) != maxAlertLines || len([]rune(out.Incident.Alerts[0].Message)) > 200 {
		t.Errorf("alerts %d, first message %d runes", len(out.Incident.Alerts), len([]rune(out.Incident.Alerts[0].Message)))
	}
	if len(out.Topology) != maxTopologyEdges || omitted[domain.EvidenceTopology] != 4 {
		t.Errorf("topology %d, omitted %v", len(out.Topology), omitted)
	}
	if len(ic.Incident.Alerts[0].Message) != 300 || len(ic.Topology) != maxTopologyEdges+4 {
		t.Error("input mutated")
	}
	if len(out.Evidence) != 1 {
		t.Error("evidence must pass through")
	}
	small := capHeader(domain.IncidentContext{Topology: []domain.TopologyEdge{{From: "a", To: "b"}}}, omitted)
	if small.Incident.Alerts != nil || len(small.Topology) != 1 || omitted[domain.EvidenceTopology] != 4 {
		t.Errorf("small context changed: %+v %v", small, omitted)
	}
}

func TestCapRuleItems(t *testing.T) {
	ic := manyRulesContext(maxRuleItems+5, 2)
	ic.Evidence = append(ic.Evidence, domain.EvidenceItem{ID: "X", Kind: domain.EvidenceLog, Summary: "  " + strings.Repeat("y", maxSummaryRunes+10) + " "})
	omitted := map[domain.EvidenceKind]int{}
	items := capRuleItems(ic, omitted)
	rules := 0
	for i, x := range items {
		if x.item.Kind == domain.EvidenceRule {
			rules++
		}
		if i > 0 && x.pos <= items[i-1].pos {
			t.Fatal("original order not kept")
		}
		if ic.Evidence[x.pos].ID != x.item.ID {
			t.Fatalf("pos %d does not point at %s", x.pos, x.item.ID)
		}
	}
	if rules != maxRuleItems || omitted[domain.EvidenceRule] != 5 {
		t.Errorf("kept %d rules, omitted %v", rules, omitted)
	}
	last := items[len(items)-1].item.Summary
	if strings.HasPrefix(last, " ") || len([]rune(last)) > maxSummaryRunes {
		t.Errorf("summary not trimmed/capped: %d runes", len([]rune(last)))
	}
}

func TestDedupeLogs(t *testing.T) {
	var in []budgetItem
	in = append(in, bi("r", domain.EvidenceRule, 0, 0, "rule"))
	in = append(in, bi("l1", domain.EvidenceLog, 50, 1, "ERROR timeout after 10ms"))
	in = append(in, bi("l2", domain.EvidenceLog, 50, 2, "ERROR timeout after 20ms"))
	in = append(in, bi("l3", domain.EvidenceLog, 50, 3, "ERROR timeout after 30ms"))
	other := bi("l4", domain.EvidenceLog, 50, 4, "ERROR timeout after 40ms")
	other.item.Target = "cache" // same template, other target: not a duplicate
	in = append(in, other)
	for i := range maxLogItems + 2 {
		in = append(in, bi(fmt.Sprintf("u%d", i), domain.EvidenceLog, 50, 5+i, "distinct "+strings.Repeat("gh", i+1)))
	}
	omitted := map[domain.EvidenceKind]int{}
	out := dedupeLogs(in, omitted)
	if out[0].item.ID != "r" || out[1].item.ID != "l1" || out[2].item.ID != "l4" {
		t.Fatalf("got %s", budgetIDs(out))
	}
	if !strings.HasSuffix(out[1].item.Summary, " (동일 패턴 2건 추가)") || strings.Contains(out[2].item.Summary, "동일") {
		t.Errorf("annotations: %q / %q", out[1].item.Summary, out[2].item.Summary)
	}
	if len(out) != 1+maxLogItems || omitted[domain.EvidenceLog] != 4 {
		t.Errorf("kept %d items, omitted %v", len(out), omitted)
	}
	if in[1].item.Summary != "ERROR timeout after 10ms" {
		t.Error("input mutated")
	}
}

func TestBudgetFitter(t *testing.T) {
	long := strings.Repeat("z", 1200) // ~400 tokens
	t.Run("forced rule and topology", func(t *testing.T) {
		omitted := map[domain.EvidenceKind]int{}
		f := newBudgetFitter(0, 50, omitted)
		f.fitTier([]budgetItem{
			bi("r1", domain.EvidenceRule, 0, 0, long), bi("t", domain.EvidenceTopology, 0, 1, long),
			bi("r2", domain.EvidenceRule, 0, 2, "short"),
		})
		f.fitTier([]budgetItem{bi("t2", domain.EvidenceTopology, 60, 3, "late")})
		got := ids(f.keptInOriginalOrder())
		if strings.Join(got, ",") != "r1,t" || omitted[domain.EvidenceRule] != 1 || omitted[domain.EvidenceTopology] != 1 {
			t.Errorf("kept %v omitted %v", got, omitted)
		}
	})
	t.Run("shrink boundary item then stop across tiers", func(t *testing.T) {
		omitted := map[domain.EvidenceKind]int{}
		f := newBudgetFitter(300, 0, omitted)
		f.fitTier([]budgetItem{bi("c1", domain.EvidenceChange, 10, 5, "small change")})
		f.fitTier([]budgetItem{bi("b1", domain.EvidenceBaseline, 20, 1, long), bi("b2", domain.EvidenceBaseline, 20, 2, "tiny")})
		f.fitTier([]budgetItem{bi("l1", domain.EvidenceLog, 50, 0, "tiny")})
		ev := f.keptInOriginalOrder()
		if strings.Join(ids(ev), ",") != "b1,c1" {
			t.Fatalf("kept %v (original order expected)", ids(ev))
		}
		if n := len(ev[0].Summary); n >= len(long) || n < minShrinkTokens {
			t.Errorf("b1 not shrunk: %d runes", n)
		}
		if f.used > f.budget || !f.stopped || omitted[domain.EvidenceBaseline] != 1 || omitted[domain.EvidenceLog] != 1 {
			t.Errorf("used %d/%d stopped %v omitted %v", f.used, f.budget, f.stopped, omitted)
		}
	})
	t.Run("too little room drops instead of shrinking", func(t *testing.T) {
		omitted := map[domain.EvidenceKind]int{}
		f := newBudgetFitter(30, 0, omitted)
		f.fitTier([]budgetItem{bi("q", domain.EvidenceQuery, 40, 0, long)})
		if ev := f.keptInOriginalOrder(); ev == nil || len(ev) != 0 || omitted[domain.EvidenceQuery] != 1 {
			t.Errorf("kept %v omitted %v", ev, omitted)
		}
	})
}
