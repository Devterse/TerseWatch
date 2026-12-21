package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

// maxRawRunes limits the fallback text appended to Telegram messages.
const maxRawRunes = 1500

// toolOutput mirrors the report_root_cause JSON schema.
type toolOutput struct {
	Cause      string `json:"cause"`
	Confidence string `json:"confidence"`
	Citations  []struct {
		EvidenceID string `json:"evidence_id"`
		Claim      string `json:"claim"`
	} `json:"citations"`
	Speculations     []string `json:"speculations"`
	ImmediateActions []string `json:"immediate_actions"`
	PermanentFixes   []string `json:"permanent_fixes"`
	Insufficient     bool     `json:"insufficient"`
	NextChecks       []string `json:"next_checks"`
}

// modelReply is the SDK-independent view of a Messages API response.
type modelReply struct {
	ToolInput  json.RawMessage // input of the report_root_cause tool_use block, nil if absent
	Text       string          // concatenated text blocks
	StopReason string
	// Token usage reported by the API (0 when unknown, e.g. in fakes).
	InputTokens, OutputTokens int64
}

// parseReply converts a reply into an Analysis and validates citations
// against validIDs (the evidence IDs actually sent). It never returns an
// error: parse failures produce Structured=false with RawText.
func parseReply(r modelReply, validIDs map[string]bool) domain.Analysis {
	if r.ToolInput == nil {
		return fallback(r, "")
	}
	var out toolOutput
	dec := json.NewDecoder(bytes.NewReader(r.ToolInput))
	if err := dec.Decode(&out); err != nil {
		return fallback(r, string(r.ToolInput))
	}
	if err := validateOutput(&out); err != nil {
		return fallback(r, string(r.ToolInput))
	}
	a := domain.Analysis{
		Cause:            strings.TrimSpace(out.Cause),
		Confidence:       domain.Confidence(out.Confidence),
		Speculations:     cleanList(out.Speculations),
		ImmediateActions: cleanList(out.ImmediateActions),
		PermanentFixes:   cleanList(out.PermanentFixes),
		Insufficient:     out.Insufficient,
		NextChecks:       cleanList(out.NextChecks),
		Structured:       true,
	}
	seen := map[string]bool{}
	for _, c := range out.Citations {
		id := strings.ToUpper(strings.Trim(strings.TrimSpace(c.EvidenceID), "[]"))
		if !validIDs[id] || seen[id+"\x00"+c.Claim] {
			continue
		}
		seen[id+"\x00"+c.Claim] = true
		a.Citations = append(a.Citations, domain.Citation{EvidenceID: id, Claim: strings.TrimSpace(c.Claim)})
	}
	if len(a.Citations) == 0 || a.Insufficient {
		a.Confidence = domain.ConfidenceLow
	}
	if a.Insufficient && a.Cause == "" {
		a.Cause = "판단 어려움"
	}
	return a
}

func validateOutput(o *toolOutput) error {
	switch domain.Confidence(o.Confidence) {
	case domain.ConfidenceHigh, domain.ConfidenceMedium, domain.ConfidenceLow:
	case "":
		o.Confidence = string(domain.ConfidenceLow)
	default:
		return fmt.Errorf("invalid confidence %q", o.Confidence)
	}
	if strings.TrimSpace(o.Cause) == "" && !o.Insufficient {
		return errors.New("empty cause")
	}
	return nil
}

func cleanList(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func fallback(r modelReply, raw string) domain.Analysis {
	text := strings.TrimSpace(r.Text)
	if text == "" {
		text = strings.TrimSpace(raw)
	}
	if text == "" && r.StopReason == "refusal" {
		text = "AI가 이 요청의 분석을 거부했습니다(refusal)."
	}
	if text == "" {
		text = "AI 응답이 비어 있습니다."
	}
	return domain.Analysis{
		Structured: false,
		RawText:    textutil.Truncate(text, maxRawRunes),
		Confidence: domain.ConfidenceLow,
	}
}
