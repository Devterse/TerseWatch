package ai

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// Defect 3 (verify report D): priority-0 rule items were never capped, so 60
// fired rules produced a ~25k-token prompt against an 8k budget.
func manyRulesContext(nRule, nOther int) domain.IncidentContext {
	var ic domain.IncidentContext
	ic.Incident.ID = 1
	ic.Incident.RootCause = "main-db"
	ic.Incident.Severity = domain.SeverityCritical
	id := 0
	for i := 0; i < nRule; i++ {
		id++
		sev := domain.SeverityWarning
		if i%7 == 3 {
			sev = domain.SeverityCritical
		}
		rule := fmt.Sprintf("rule_%02d", i)
		ic.Incident.Alerts = append(ic.Incident.Alerts, domain.AlertEvent{State: domain.AlertFiring, Rule: rule,
			Target: fmt.Sprintf("svc-%d", i), Signal: "threshold", Severity: sev, Message: "대상 응답 없음"})
		ic.Evidence = append(ic.Evidence, domain.EvidenceItem{ID: fmt.Sprintf("E%d", id), Kind: domain.EvidenceRule,
			Target: fmt.Sprintf("svc-%d", i), Priority: domain.PriorityRule,
			Summary: fmt.Sprintf("svc-%d 응답 없음 (%s) ", i, rule) + strings.Repeat("가", 400)})
	}
	id++
	ic.Evidence = append(ic.Evidence, domain.EvidenceItem{ID: fmt.Sprintf("E%d", id), Kind: domain.EvidenceTopology,
		Target: "main-db", Priority: domain.PriorityRule, Summary: "root cause: main-db / impact: svc-0; depends_on: svc-0→main-db"})
	kinds := []struct {
		k domain.EvidenceKind
		p int
	}{{domain.EvidenceChange, 10}, {domain.EvidenceBaseline, 20}, {domain.EvidenceSimilarIncident, 30}, {domain.EvidenceLock, 40}, {domain.EvidenceLog, 50}}
	for i := 0; i < nOther; i++ {
		id++
		k := kinds[i%len(kinds)]
		ic.Evidence = append(ic.Evidence, domain.EvidenceItem{ID: fmt.Sprintf("E%d", id), Kind: k.k, Priority: k.p,
			Summary: fmt.Sprintf("item %d ", i) + strings.Repeat("x", 450)})
	}
	return ic
}

func TestApplyBudgetCapsRuleItems(t *testing.T) {
	m, _ := NewMasker(nil)
	for _, c := range [][2]int{{1, 200}, {20, 50}, {60, 10}, {200, 0}} {
		ic := manyRulesContext(c[0], c[1])
		br := applyBudget(ic, defaultInputBudget())
		prompt := m.Mask(buildUserPrompt(br))
		if got := estimateTokens(prompt); got > defaultInputBudget() {
			t.Errorf("rules=%d other=%d: prompt ~%d tokens > budget %d", c[0], c[1], got, defaultInputBudget())
		}
		rules, topo := 0, 0
		for _, it := range br.ctx.Evidence {
			switch it.Kind {
			case domain.EvidenceRule:
				rules++
			case domain.EvidenceTopology:
				topo++
			}
		}
		if rules == 0 || rules > maxRuleItems || topo != 1 {
			t.Errorf("rules=%d: kept %d rule items (max %d), %d topology", c[0], rules, maxRuleItems, topo)
		}
		if c[0] > maxRuleItems {
			if br.omitted[domain.EvidenceRule] != c[0]-rules {
				t.Errorf("rules=%d: omitted rule count %d, want %d", c[0], br.omitted[domain.EvidenceRule], c[0]-rules)
			}
			if !strings.Contains(prompt, fmt.Sprintf("룰 %d건", c[0]-rules)) {
				t.Errorf("rules=%d: prompt lacks the omitted-rules note", c[0])
			}
		}
	}
}

func TestApplyBudgetRuleCapPrefersSevereThenEarliest(t *testing.T) {
	ic := manyRulesContext(40, 0)
	br := applyBudget(ic, 1<<20)
	var kept []string
	for _, it := range br.ctx.Evidence {
		if it.Kind == domain.EvidenceRule {
			kept = append(kept, it.Target)
		}
	}
	// critical alerts are i%7==3: svc-3, 10, 17, 24, 31, 38 (6), then the
	// earliest warnings svc-0, 1, 2, 4 fill the cap of 10; original order kept.
	want := "svc-0,svc-1,svc-2,svc-3,svc-4,svc-10,svc-17,svc-24,svc-31,svc-38"
	if got := strings.Join(kept, ","); got != want {
		t.Fatalf("kept rules %s\nwant       %s", got, want)
	}
}

func TestApplyBudgetCountsScaffolding(t *testing.T) {
	// A normal mix used to overshoot slightly (8,087 / 8,539) because section
	// headers and the omission footer were not counted.
	ic := manyRulesContext(3, 300)
	for _, budget := range []int{1500, 4000, defaultInputBudget()} {
		br := applyBudget(ic, budget)
		if got := estimateTokens(buildUserPrompt(br)); got > budget {
			t.Errorf("budget %d: prompt ~%d tokens", budget, got)
		}
	}
}
