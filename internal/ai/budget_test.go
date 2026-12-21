package ai

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// sampleContext builds a realistic context with every evidence kind.
func sampleContext() domain.IncidentContext {
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	return domain.IncidentContext{
		Incident: domain.Incident{
			ID: 42, RootCause: "main-db", Impacted: []string{"terselog"},
			Severity: domain.SeverityCritical, Status: domain.IncidentOpen,
			Summary:   "main-db 커넥션 포화, terselog p95 상승",
			StartedAt: t0,
			Signature: domain.IncidentSignature{RootCause: "main-db", Rule: "mysql_connections_high", Signal: "threshold"},
			Alerts: []domain.AlertEvent{{State: domain.AlertFiring, Rule: "mysql_connections_high", Target: "main-db",
				Signal: "threshold", Metric: "mysql.threads_connected", Value: 148, Threshold: 140, Op: ">",
				Message: "threads_connected 148 > 140 (5m)"}},
		},
		Topology: []domain.TopologyEdge{{From: "terselog", To: "main-db"}},
		Changes: []domain.ChangeEvent{{Target: "terselog", Kind: domain.ChangeDeploy, At: t0.Add(-2 * time.Hour),
			Detail: map[string]string{"version": "v1.4.2", "commit": "abc123", "note": "deployed by ops password=ChangeDetailSecret99"}}},
		Similar: []domain.SimilarIncident{{IncidentID: 31, StartedAt: t0.Add(-30 * 24 * time.Hour), Duration: 20 * time.Minute,
			Resolution: "커넥션 풀 20→40, 담당 ops-lead@example.com", Match: domain.MatchSignature}},
		Evidence: []domain.EvidenceItem{
			{ID: "E1", Kind: domain.EvidenceRule, Target: "main-db", Summary: "mysql_connections_high: threads_connected 148 > 140 for 5m", Priority: domain.PriorityRule},
			{ID: "E2", Kind: domain.EvidenceTopology, Summary: "terselog -> main-db", Priority: domain.PriorityRule},
			{ID: "E3", Kind: domain.EvidenceChange, Target: "terselog", Summary: "2h 전 배포 v1.4.1→v1.4.2 (commit abc123), note: password=ChangeDetailSecret99", Priority: domain.PriorityChange},
			{ID: "E4", Kind: domain.EvidenceBaseline, Target: "main-db", Summary: "threads_connected 현재 148, 지난주 같은 시각 35, 24h 평균 40", Priority: domain.PriorityBaseline},
			{ID: "E5", Kind: domain.EvidenceSimilarIncident, Target: "main-db", Summary: "#31 (30일 전, 20분) 해결: 커넥션 풀 20→40, 담당 ops-lead@example.com", Priority: domain.PrioritySimilar},
			{ID: "E6", Kind: domain.EvidenceQuery, Target: "main-db", Summary: "120s SELECT * FROM orders WHERE customer_email = 'victim@example.com'", Priority: domain.PriorityLockOrQ},
			{ID: "E7", Kind: domain.EvidenceLock, Target: "main-db", Summary: "lock wait 45s on orders (trx 991 waits 990)", Priority: domain.PriorityLockOrQ},
			{ID: "E8", Kind: domain.EvidenceLog, Target: "terselog", Summary: "ERROR HikariPool-1 - Connection is not available, request timed out after 30000ms", Priority: domain.PriorityLog},
			{ID: "E9", Kind: domain.EvidenceLog, Target: "terselog", Summary: "ERROR HikariPool-1 - Connection is not available, request timed out after 30001ms", Priority: domain.PriorityLog},
			{ID: "E10", Kind: domain.EvidenceRedisInfo, Target: "cache", Summary: "used_memory 1.2G / maxmemory 2G", Priority: domain.PriorityOther},
		},
		CreatedAt: t0,
	}
}

func ids(items []domain.EvidenceItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func TestEstimateTokens(t *testing.T) {
	if got := estimateTokens("abcdef"); got != 2 {
		t.Fatalf("ascii: %d", got)
	}
	if got := estimateTokens("가나다"); got != 3 {
		t.Fatalf("hangul: %d", got)
	}
}

func TestApplyBudgetKeepsAllWhenRoomy(t *testing.T) {
	br := applyBudget(sampleContext(), 8000)
	got := strings.Join(ids(br.ctx.Evidence), ",")
	// E9 deduped into E8 by log template; original order preserved.
	if got != "E1,E2,E3,E4,E5,E6,E7,E8,E10" {
		t.Fatalf("got %s", got)
	}
	if !strings.Contains(br.ctx.Evidence[7].Summary, "동일 패턴 1건 추가") {
		t.Fatalf("dedupe annotation missing: %q", br.ctx.Evidence[7].Summary)
	}
	if len(br.omitted) != 0 {
		t.Fatalf("omitted %v", br.omitted)
	}
}

func TestApplyBudgetDropsLowestPriorityFirst(t *testing.T) {
	ic := sampleContext()
	full := estimateTokens(buildUserPrompt(applyBudget(ic, 1<<20)))
	prev := 1 << 30
	// Shrink the budget step by step: the kept set must always be a prefix in
	// priority order (rule, change, baseline, similar, lock/query, log, other).
	order := map[string]int{"E1": 0, "E2": 0, "E3": 1, "E4": 2, "E5": 3, "E6": 4, "E7": 4, "E8": 5, "E10": 6}
	for budget := full; budget > 50; budget -= 15 {
		br := applyBudget(ic, budget)
		maxKept := -1
		for _, it := range br.ctx.Evidence {
			maxKept = max(maxKept, order[it.ID])
		}
		// every item with lower priority rank than maxKept must be present (allow one shrunk boundary item)
		present := map[string]bool{}
		for _, it := range br.ctx.Evidence {
			present[it.ID] = true
		}
		for id, rank := range order {
			if rank < maxKept && !present[id] {
				t.Fatalf("budget %d: %s (rank %d) dropped while rank %d kept: %v", budget, id, rank, maxKept, ids(br.ctx.Evidence))
			}
		}
		if !present["E1"] || !present["E2"] {
			t.Fatalf("budget %d: rule/topology must always be kept", budget)
		}
		if n := len(br.ctx.Evidence); n > prev {
			t.Fatalf("budget %d: kept more items (%d) than with larger budget (%d)", budget, n, prev)
		}
		prev = len(br.ctx.Evidence)
	}
	br := applyBudget(ic, 60)
	if got := strings.Join(ids(br.ctx.Evidence), ","); got != "E1,E2" && got != "E1,E2,E3" {
		t.Fatalf("tiny budget kept %s", got)
	}
	if br.omitted[domain.EvidenceLog] == 0 || br.omitted[domain.EvidenceRedisInfo] == 0 {
		t.Fatalf("omitted counts %v", br.omitted)
	}
	if !strings.Contains(buildUserPrompt(br), "토큰 예산으로 생략") {
		t.Fatal("omission note missing")
	}
}

func TestApplyBudgetRespectsBudget(t *testing.T) {
	ic := sampleContext()
	for i := 0; i < 200; i++ {
		ic.Evidence = append(ic.Evidence, domain.EvidenceItem{
			ID: fmt.Sprintf("E%d", 100+i), Kind: domain.EvidenceLog, Target: "terselog",
			Summary: fmt.Sprintf("ERROR distinct failure kind-%c%c %s", 'a'+i%26, 'a'+i/26, strings.Repeat("x", 300)), Priority: domain.PriorityLog,
		})
	}
	for _, budget := range []int{800, 2000, 8000} {
		br := applyBudget(ic, budget)
		got := estimateTokens(buildUserPrompt(br))
		// prompt adds section headers and the closing instruction (~150 tokens) on top of items
		if got > budget+250 {
			t.Fatalf("budget %d: prompt ~%d tokens", budget, got)
		}
		logs := 0
		for _, it := range br.ctx.Evidence {
			if it.Kind == domain.EvidenceLog {
				logs++
			}
		}
		if logs > maxLogItems {
			t.Fatalf("logs kept %d > %d", logs, maxLogItems)
		}
	}
}

func TestApplyBudgetCapsLongSummaries(t *testing.T) {
	ic := sampleContext()
	ic.Evidence[0].Summary = strings.Repeat("가", 5000)
	ic.Incident.Summary = strings.Repeat("나", 5000)
	br := applyBudget(ic, 8000)
	if n := len([]rune(br.ctx.Evidence[0].Summary)); n > maxSummaryRunes {
		t.Fatalf("summary %d runes", n)
	}
	if n := len([]rune(br.ctx.Incident.Summary)); n > maxIncidentRunes {
		t.Fatalf("incident summary %d runes", n)
	}
	// input must not be mutated
	if len([]rune(ic.Evidence[0].Summary)) != 5000 {
		t.Fatal("input mutated")
	}
}

func TestLogTemplate(t *testing.T) {
	a := logTemplate("timeout after 30000ms id=0xdeadbeefcafe user='bob'")
	b := logTemplate("timeout after 15ms   id=0x1234567890ab user='alice'")
	if a != b {
		t.Fatalf("%q != %q", a, b)
	}
}
