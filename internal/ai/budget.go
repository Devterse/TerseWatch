package ai

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

// Token estimation
//
// We never call the token-counting API (that would itself send unmasked text
// and cost a round trip). Instead estimateTokens over-estimates:
//
//	tokens ≈ ceil(asciiRunes / 3) + nonASCIIRunes
//
// Claude's tokenizer averages ~3.5-4 ASCII characters per token and at most
// about one token per Hangul syllable, so the estimate errs on the safe side.
// The budget (cfg.InputTokenBudget) applies to the dynamic user message; the
// fixed system prompt and tool schema (~1k tokens) come on top of it.
func estimateTokens(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			other++
		}
	}
	return (ascii+2)/3 + other
}

const (
	maxSummaryRunes  = 500 // per evidence item
	maxIncidentRunes = 600 // incident summary
	maxAlertLines    = 10
	maxRuleItems     = 10 // rule evidence items kept (most severe, then earliest)
	maxTopologyEdges = 20
	maxLogItems      = 10 // top N log templates after dedupe
	minShrinkTokens  = 40 // below this, an item that does not fit is dropped instead of shrunk
)

var (
	reLogQuoted = regexp.MustCompile(`'[^']*'|"[^"]*"`)
	reLogHex    = regexp.MustCompile(`\b(?:0x)?[0-9a-fA-F]{8,}\b`)
	reLogNum    = regexp.MustCompile(`\d+`)
	reSpaces    = regexp.MustCompile(`\s+`)
)

// logTemplate normalises a log summary so that lines differing only in
// numbers, ids or quoted values dedupe together.
func logTemplate(s string) string {
	s = reLogQuoted.ReplaceAllString(s, "?")
	s = reLogHex.ReplaceAllString(s, "#")
	s = reLogNum.ReplaceAllString(s, "#")
	return strings.TrimSpace(reSpaces.ReplaceAllString(s, " "))
}

// budgetResult is the truncated analysis input.
type budgetResult struct {
	ctx     domain.IncidentContext // copy with Evidence reduced and texts shortened
	omitted map[domain.EvidenceKind]int
}

// budgetTier is one rung of the evidence priority ladder.
type budgetTier struct {
	name     string
	priority int // lowest EvidenceItem.Priority that belongs to this tier
}

// budgetTiers is the order in which evidence competes for the token budget
// (CLAUDE.md "토큰 예산"): rule firing + topology > recent changes >
// baselines > similar incidents > locks/running queries > error logs >
// everything else. An item belongs to the last tier whose priority is <= its
// own Priority (items below the first tier join the first). Inside a tier
// items are ordered by Priority, then by their original position, so the
// concatenation of all tiers is exactly a stable sort by Priority.
var budgetTiers = []budgetTier{
	{"rule+topology", domain.PriorityRule},
	{"changes", domain.PriorityChange},
	{"baselines", domain.PriorityBaseline},
	{"similar incidents", domain.PrioritySimilar},
	{"locks/queries", domain.PriorityLockOrQ},
	{"logs", domain.PriorityLog},
	{"other", domain.PriorityOther},
}

// budgetItem is an evidence item being budgeted, with its index in the
// original ic.Evidence (used to restore the original order at the end).
type budgetItem struct {
	item domain.EvidenceItem
	pos  int
}

// applyBudget shortens ic so that the rendered prompt fits approximately in
// budget tokens. Items compete for the budget in budgetTiers order; within the
// same priority the original order is kept. Items are never renumbered: the
// evidence IDs that survive are exactly the IDs the incident package
// assigned.
//
// Steps:
//  1. capHeader: cap the incident summary, alert lines (maxAlertLines, each
//     message 200 runes) and topology edges (maxTopologyEdges);
//  2. capRuleItems: keep at most maxRuleItems rule items, the most severe
//     alerts first (critical before warning, matched by target + rule name),
//     then the earliest; the rest are counted as omitted ("룰 N건"); every
//     surviving summary is trimmed and capped at maxSummaryRunes;
//  3. dedupeLogs: collapse log items by template, keeping the first
//     occurrence and annotating the duplicate count, then keep only the top
//     maxLogItems templates;
//  4. budgetFitter charges the fixed scaffolding (header, section titles, the
//     closing instruction and a worst-case omission footer) and then fits
//     each tier (splitTiers) into the remaining budget: the first item that
//     does not fit is shrunk to the remaining budget if that leaves a useful
//     amount, and every item after it is dropped (so a lower-priority item is
//     never kept while a higher-priority one is dropped). Topology items and
//     the first rule item are always kept, so the model always sees what
//     fired;
//  5. keptInOriginalOrder: the final accounting restores the original order
//     of the kept items (sections group by kind later).
//
// The estimate is of the unmasked text; masking placeholders can make the
// sent prompt differ by a few tokens either way.
func applyBudget(ic domain.IncidentContext, budget int) budgetResult {
	omitted := map[domain.EvidenceKind]int{}
	out := capHeader(ic, omitted)
	items := dedupeLogs(capRuleItems(ic, omitted), omitted)

	f := newBudgetFitter(budget, scaffoldingTokens(out), omitted)
	for _, tier := range splitTiers(items) {
		f.fitTier(tier)
	}
	out.Evidence = f.keptInOriginalOrder()
	return budgetResult{ctx: out, omitted: omitted}
}

// capHeader returns a copy of ic with the incident summary, the alert lines
// and the topology capped. Topology edges beyond the cap are counted in
// omitted. ic is not mutated; Evidence is left as is.
func capHeader(ic domain.IncidentContext, omitted map[domain.EvidenceKind]int) domain.IncidentContext {
	out := ic
	out.Incident.Summary = textutil.Truncate(ic.Incident.Summary, maxIncidentRunes)
	if len(ic.Incident.Alerts) > 0 {
		n := min(len(ic.Incident.Alerts), maxAlertLines)
		al := make([]domain.AlertEvent, n)
		copy(al, ic.Incident.Alerts[:n])
		for i := range al {
			al[i].Message = textutil.Truncate(al[i].Message, 200)
		}
		out.Incident.Alerts = al
	}
	if len(ic.Topology) > maxTopologyEdges {
		out.Topology = ic.Topology[:maxTopologyEdges:maxTopologyEdges]
		omitted[domain.EvidenceTopology] += len(ic.Topology) - maxTopologyEdges
	}
	return out
}

// capRuleItems copies ic.Evidence without the rule items selectRuleItems
// drops (counted in omitted), trimming every summary and capping it at
// maxSummaryRunes. The original order and positions are kept.
func capRuleItems(ic domain.IncidentContext, omitted map[domain.EvidenceKind]int) []budgetItem {
	keepRule := selectRuleItems(ic)
	items := make([]budgetItem, 0, len(ic.Evidence))
	for i, it := range ic.Evidence {
		if it.Kind == domain.EvidenceRule && !keepRule[i] {
			omitted[it.Kind]++
			continue
		}
		it.Summary = textutil.Truncate(strings.TrimSpace(it.Summary), maxSummaryRunes)
		items = append(items, budgetItem{it, i})
	}
	return items
}

// dedupeLogs collapses log items with the same target and logTemplate into
// the first occurrence, which gets a " (동일 패턴 N건 추가)" note, and keeps
// at most maxLogItems distinct templates; later new templates are counted in
// omitted. Non-log items pass through untouched, in order.
func dedupeLogs(in []budgetItem, omitted map[domain.EvidenceKind]int) []budgetItem {
	seenTmpl := map[string]int{} // target|template -> index in items
	dupCount := map[int]int{}
	var items []budgetItem
	logs := 0
	for _, x := range in {
		if x.item.Kind == domain.EvidenceLog {
			key := x.item.Target + "|" + logTemplate(x.item.Summary)
			if idx, ok := seenTmpl[key]; ok {
				dupCount[idx]++
				continue
			}
			if logs >= maxLogItems {
				omitted[x.item.Kind]++
				continue
			}
			logs++
			seenTmpl[key] = len(items)
		}
		items = append(items, x)
	}
	for idx, n := range dupCount {
		items[idx].item.Summary += " (동일 패턴 " + strconv.Itoa(n) + "건 추가)"
	}
	return items
}

// tierIndex returns the index in budgetTiers of the tier priority p belongs to.
func tierIndex(p int) int {
	idx := 0
	for i, t := range budgetTiers {
		if p >= t.priority {
			idx = i
		}
	}
	return idx
}

// splitTiers partitions items into len(budgetTiers) tiers (some possibly
// empty), each stably sorted by Priority. Concatenated, the tiers equal a
// stable sort of items by Priority.
func splitTiers(items []budgetItem) [][]budgetItem {
	tiers := make([][]budgetItem, len(budgetTiers))
	for _, x := range items {
		i := tierIndex(x.item.Priority)
		tiers[i] = append(tiers[i], x)
	}
	for _, t := range tiers {
		sort.SliceStable(t, func(a, b int) bool { return t[a].item.Priority < t[b].item.Priority })
	}
	return tiers
}

// budgetFitter greedily admits items into the budget across tiers. Its state
// carries over from one tier to the next: once an item does not fit, every
// later item, in this tier or a lower one, is dropped.
type budgetFitter struct {
	budget    int
	used      int
	stopped   bool
	firstRule bool // the next rule item reached is the first one (forced)
	kept      []budgetItem
	omitted   map[domain.EvidenceKind]int
}

// newBudgetFitter starts with the scaffolding tokens already charged.
func newBudgetFitter(budget, scaffolding int, omitted map[domain.EvidenceKind]int) *budgetFitter {
	return &budgetFitter{budget: budget, used: scaffolding, firstRule: true, omitted: omitted}
}

// fitTier fits the items of one tier, in order, into the remaining budget.
func (f *budgetFitter) fitTier(tier []budgetItem) {
	for _, x := range tier {
		f.fit(x)
	}
}

// fit admits, shrinks or drops one item.
func (f *budgetFitter) fit(x budgetItem) {
	if f.stopped {
		f.omitted[x.item.Kind]++
		return
	}
	cost := estimateTokens(renderItem(x.item)) + 1
	forced := x.item.Kind == domain.EvidenceTopology || (x.item.Kind == domain.EvidenceRule && f.firstRule)
	if x.item.Kind == domain.EvidenceRule {
		f.firstRule = false
	}
	if forced || f.used+cost <= f.budget {
		f.used += cost
		f.kept = append(f.kept, x)
		return
	}
	// Shrink conservatively: one token per rune keeps us under budget for
	// any script.
	empty := x.item
	empty.Summary = ""
	room := f.budget - f.used - estimateTokens(renderItem(empty)) - 3
	if room >= minShrinkTokens {
		x.item.Summary = textutil.Truncate(x.item.Summary, room)
		f.used += estimateTokens(renderItem(x.item)) + 1
		f.kept = append(f.kept, x)
	} else {
		f.omitted[x.item.Kind]++
	}
	f.stopped = true
}

// keptInOriginalOrder returns the kept items in their original evidence
// order (never nil).
func (f *budgetFitter) keptInOriginalOrder() []domain.EvidenceItem {
	kept := f.kept
	sort.SliceStable(kept, func(a, b int) bool { return kept[a].pos < kept[b].pos })
	ev := make([]domain.EvidenceItem, len(kept))
	for i, x := range kept {
		ev[i] = x.item
	}
	return ev
}

// selectRuleItems returns the indexes (into ic.Evidence) of the rule items to
// keep: at most maxRuleItems, critical alerts first, then the earliest.
func selectRuleItems(ic domain.IncidentContext) map[int]bool {
	type cand struct{ idx, rank int }
	var cands []cand
	for i, it := range ic.Evidence {
		if it.Kind == domain.EvidenceRule {
			cands = append(cands, cand{i, severityRank(ic.Incident.Alerts, it)})
		}
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].rank < cands[b].rank })
	keep := make(map[int]bool, min(len(cands), maxRuleItems))
	for i, c := range cands {
		if i == maxRuleItems {
			break
		}
		keep[c.idx] = true
	}
	return keep
}

// severityRank is 0 for an item that belongs to a critical alert (same
// target, rule name in the summary), 1 otherwise.
func severityRank(alerts []domain.AlertEvent, it domain.EvidenceItem) int {
	for _, a := range alerts {
		if a.Severity == domain.SeverityCritical && a.Target == it.Target && a.Rule != "" && strings.Contains(it.Summary, a.Rule) {
			return 0
		}
	}
	return 1
}

// scaffoldingTokens estimates the prompt without any evidence item: header,
// section titles with their "(없음)" placeholders, the closing instruction
// and an omission footer naming every kind.
func scaffoldingTokens(ic domain.IncidentContext) int {
	ic.Evidence = nil
	worst := make(map[domain.EvidenceKind]int, len(kindLabel))
	for k := range kindLabel {
		worst[k] = 9999
	}
	worst["other_kind"] = 9999
	return estimateTokens(buildUserPrompt(budgetResult{ctx: ic, omitted: worst}))
}
