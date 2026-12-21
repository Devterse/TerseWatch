//go:build aieval

// AI accuracy evaluation against the real Claude API. Never runs in the
// default `go test` or CI. Run manually:
//
//	TERSEWATCH_AI_EVAL=1 ANTHROPIC_API_KEY=... go test -tags=aieval -run TestAIEval -v ./internal/ai/...
//
// Optional: TERSEWATCH_AI_EVAL_MODEL overrides the model.
package ai

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

func TestAIEval(t *testing.T) {
	if os.Getenv("TERSEWATCH_AI_EVAL") != "1" {
		t.Skip("set TERSEWATCH_AI_EVAL=1 to run the real-API evaluation")
	}
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("ANTHROPIC_API_KEY not set")
	}
	cfg := config.AIConfig{
		Model:             config.DefaultAIConfig().Model,
		InputTokenBudget:  defaultInputBudget(),
		OutputTokenBudget: defaultOutputBudget(),
		Timeout:           config.Duration(90 * time.Second),
		RatePerHour:       100,
		MaxConcurrent:     1,
	}
	if m := os.Getenv("TERSEWATCH_AI_EVAL_MODEL"); m != "" {
		cfg.Model = m
	}
	a, err := NewAnalyzer(cfg, key, WithPerIncidentLimit(0), WithMaxRetries(2))
	if err != nil {
		t.Fatal(err)
	}

	type row struct {
		name, target, category, cite, conf, insuff, structured, verdict, cause string
	}
	var rows []row
	hits := 0
	for _, sc := range loadEvalScenarios(t) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		res, err := a.Analyze(ctx, sc.Context)
		cancel()
		r := row{name: sc.Name}
		if err != nil {
			r.verdict, r.cause = "ERROR", err.Error()
			rows = append(rows, r)
			continue
		}
		ex := sc.Expected
		mark := func(ok bool) string {
			if ok {
				return "✓"
			}
			return "✗"
		}
		cited := map[string]bool{}
		for _, c := range res.Citations {
			cited[c.EvidenceID] = true
		}
		citeOK := true
		for _, id := range ex.MustCite {
			citeOK = citeOK && cited[id]
		}
		kwOK := false
		for _, kw := range ex.CauseKeywords {
			if strings.Contains(strings.ToLower(res.Cause), strings.ToLower(kw)) {
				kwOK = true
			}
		}
		targetOK := ex.ExpectInsufficient || strings.Contains(res.Cause, ex.RootCauseTarget) || kwOK
		confOK := slices.Contains(ex.AllowedConfidence, string(res.Confidence))
		insuffOK := res.Insufficient == ex.ExpectInsufficient
		ok := res.Structured && citeOK && kwOK && targetOK && confOK && insuffOK
		if ok {
			hits++
		}
		r.target, r.category, r.cite = mark(targetOK), mark(kwOK), mark(citeOK)
		r.conf = fmt.Sprintf("%s %s", mark(confOK), res.Confidence)
		r.insuff, r.structured = mark(insuffOK), mark(res.Structured)
		r.verdict = map[bool]string{true: "HIT", false: "MISS"}[ok]
		r.cause = textutil.Truncate(strings.ReplaceAll(res.Cause+res.RawText, "\n", " "), 80)
		rows = append(rows, r)
		t.Logf("%s analysis:\n%s", sc.Name, notify.RenderAnalysis(res))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\nAI eval (%s): %d/%d hit\n", cfg.Model, hits, len(rows))
	fmt.Fprintf(&b, "| scenario | result | target | category | must_cite | confidence | insufficient | structured | cause |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			r.name, r.verdict, r.target, r.category, r.cite, r.conf, r.insuff, r.structured, r.cause)
	}
	t.Log(b.String())
	fmt.Println(b.String())
}
