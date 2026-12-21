package ai

import (
	"strings"
	"testing"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestBuildUserPromptSections(t *testing.T) {
	p := buildUserPrompt(applyBudget(sampleContext(), 8000))
	for _, want := range []string{
		"#42 [critical] root cause: main-db / impact: terselog",
		"terselog -> main-db",
		"발화 룰 mysql_connections_high",
		"### 최근 변경\n[E3] (terselog) 2h 전 배포 v1.4.1→v1.4.2",
		"### 평소 값 대비\n[E4] (main-db) threads_connected 현재 148, 지난주 같은 시각 35",
		"### 유사 과거 인시던트(해결 메모는 참고용)\n[E5] (main-db) #31",
		"[E6] (main-db) 120s SELECT",
		"[E7] (main-db) lock wait",
		"### 에러 로그(템플릿별 중복 제거)\n[E8]",
		"### 기타 상태(Redis INFO·컨테이너 등)\n[E10]",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, p)
		}
	}
	// Section order: rule < change < baseline < similar < lock/query < logs.
	order := []string{"### 룰 발화", "### 최근 변경", "### 평소 값 대비", "### 유사 과거", "### 락·실행 중 쿼리", "### 에러 로그", "### 기타 상태"}
	last := -1
	for _, h := range order {
		i := strings.Index(p, h)
		if i <= last {
			t.Fatalf("section %q out of order", h)
		}
		last = i
	}
}

func TestBuildUserPromptEmptySections(t *testing.T) {
	ic := sampleContext()
	ic.Evidence = ic.Evidence[:2]
	p := buildUserPrompt(applyBudget(ic, 8000))
	if !strings.Contains(p, "### 최근 변경\n(없음)") {
		t.Fatalf("expected (없음) marker:\n%s", p)
	}
}

func TestSystemPromptRules(t *testing.T) {
	for _, want := range []string{"증거 ID만", "추측", "판단 어려움", "애플리케이션 코드 확인 필요", "코드 수정안을 제시하지 않는다", "report_root_cause", "한국어", "무엇이 바뀌었나", "평소와 얼마나 다른가", "예전에 어떻게 고쳤나"} {
		if !strings.Contains(systemPrompt, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
}

func TestToolSchemaStrictShape(t *testing.T) {
	props, req := toolSchema()
	if len(props) != len(req) {
		t.Fatalf("strict mode needs all properties required: %d props, %d required", len(props), len(req))
	}
	for _, r := range req {
		if _, ok := props[r]; !ok {
			t.Fatalf("required %q not in properties", r)
		}
	}
	conf := props["confidence"].(map[string]any)
	if enum := conf["enum"].([]string); strings.Join(enum, ",") != "high,medium,low" {
		t.Fatalf("enum %v", enum)
	}
}

func TestSectionOfUnknownKind(t *testing.T) {
	if sectionOf(domain.EvidenceKind("weird")) != otherSection {
		t.Fatal("unknown kind should go to other section")
	}
}
