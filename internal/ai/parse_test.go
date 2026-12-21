package ai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Devterse/TerseWatch/internal/domain"
)

var validSet = map[string]bool{"E1": true, "E2": true, "E3": true}

func TestParseReplyValid(t *testing.T) {
	in := `{"cause":"배포 v1.4.2 이후 커넥션 풀 고갈","confidence":"high",
	"citations":[{"evidence_id":"E3","claim":"2h 전 배포"},{"evidence_id":"[e1]","claim":"커넥션 포화"},{"evidence_id":"E99","claim":"지어낸 증거"}],
	"speculations":["추측: 쿼리 증가"],"immediate_actions":["v1.4.1로 롤백"," "],"permanent_fixes":["풀 크기 검토"],
	"insufficient":false,"next_checks":[]}`
	a := parseReply(modelReply{ToolInput: json.RawMessage(in)}, validSet)
	if !a.Structured || a.Confidence != domain.ConfidenceHigh {
		t.Fatalf("%+v", a)
	}
	if len(a.Citations) != 2 || a.Citations[0].EvidenceID != "E3" || a.Citations[1].EvidenceID != "E1" {
		t.Fatalf("citations %+v", a.Citations)
	}
	if len(a.ImmediateActions) != 1 {
		t.Fatalf("blank entries should be dropped: %v", a.ImmediateActions)
	}
}

func TestParseReplyAllCitationsInvalidDowngrades(t *testing.T) {
	in := `{"cause":"x","confidence":"high","citations":[{"evidence_id":"E42","claim":"c"}],"speculations":[],"immediate_actions":[],"permanent_fixes":[],"insufficient":false,"next_checks":[]}`
	a := parseReply(modelReply{ToolInput: json.RawMessage(in)}, validSet)
	if !a.Structured || len(a.Citations) != 0 || a.Confidence != domain.ConfidenceLow {
		t.Fatalf("%+v", a)
	}
}

func TestParseReplyInsufficient(t *testing.T) {
	in := `{"cause":"","confidence":"medium","citations":[{"evidence_id":"E1","claim":"룰 발화만 있음"}],"speculations":[],"immediate_actions":[],"permanent_fixes":[],"insufficient":true,"next_checks":["slow log 확인"]}`
	a := parseReply(modelReply{ToolInput: json.RawMessage(in)}, validSet)
	if !a.Structured || !a.Insufficient || a.Cause != "판단 어려움" || a.Confidence != domain.ConfidenceLow || len(a.NextChecks) != 1 {
		t.Fatalf("%+v", a)
	}
}

func TestParseReplyFallbacks(t *testing.T) {
	long := strings.Repeat("가", 3000)
	tests := []struct {
		name string
		r    modelReply
		want string
	}{
		{"text only", modelReply{Text: "원인은 디스크 부족으로 보입니다."}, "원인은 디스크"},
		{"wrong types", modelReply{ToolInput: json.RawMessage(`{"cause":123}`), Text: "설명"}, "설명"},
		{"bad enum", modelReply{ToolInput: json.RawMessage(`{"cause":"x","confidence":"very high"}`)}, `"very high"`},
		{"empty cause", modelReply{ToolInput: json.RawMessage(`{"cause":"","confidence":"low"}`), Text: "t"}, "t"},
		{"refusal", modelReply{StopReason: "refusal"}, "거부"},
		{"empty", modelReply{}, "비어"},
		{"long", modelReply{Text: long}, "…"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := parseReply(tc.r, validSet)
			if a.Structured {
				t.Fatalf("expected Structured=false: %+v", a)
			}
			if !strings.Contains(a.RawText, tc.want) {
				t.Fatalf("raw %q missing %q", a.RawText, tc.want)
			}
			if n := len([]rune(a.RawText)); n > maxRawRunes {
				t.Fatalf("raw text %d runes", n)
			}
		})
	}
}
