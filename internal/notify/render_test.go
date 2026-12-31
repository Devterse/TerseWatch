package notify

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func fp(v float64) *float64 { return &v }

func sampleContext() domain.IncidentContext {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	return domain.IncidentContext{
		CreatedAt: now,
		Incident: domain.Incident{
			ID:        42,
			RootCause: "main-db",
			Impacted:  []string{"terselog"},
			Severity:  domain.SeverityCritical,
			StartedAt: now.Add(-time.Minute),
			Alerts: []domain.AlertEvent{
				{Rule: "db_connections_high", Target: "main-db", Metric: "mysql.connections_used_percent", Value: 97, Threshold: 85, Op: ">"},
				{Rule: "target_down", Target: "terselog", Metric: domain.MetricUp, Signal: "down"},
			},
		},
		Baselines: []domain.Baseline{
			{Target: "terselog", Metric: "http.p95", Current: 1800, LastWeek: fp(200), Rolling24h: fp(250), Unit: "ms"},
			{Target: "main-db", Metric: "mysql.threads_running", Current: 40},
		},
		Changes: []domain.ChangeEvent{
			{Target: "terselog", Kind: domain.ChangeImageChange, At: now.Add(-2 * time.Hour), Detail: map[string]string{"old_image": "reg/terselog:v1.4.1", "new_image": "reg/terselog:v1.4.2"}},
			{Target: "terselog", Kind: domain.ChangeDeploy, At: now.Add(-125 * time.Minute), Detail: map[string]string{"version": "v1.4.2", "commit": "abc1234def"}},
		},
		Similar: []domain.SimilarIncident{
			{IncidentID: 31, Resolution: "커넥션 풀 20→40", Match: domain.MatchSignature, Duration: 12 * time.Minute},
			{IncidentID: 12, Match: domain.MatchTargetOnly},
		},
		Evidence: []domain.EvidenceItem{{ID: "E1"}, {ID: "E2"}, {ID: "E3"}},
	}
}

func TestRenderIncident(t *testing.T) {
	got := RenderIncident(sampleContext())
	for _, want := range []string{
		"🚨 인시던트 #42 [심각]",
		"root cause: main-db / impact: terselog",
		"- 🔴 db_connections_high: main-db mysql.connections_used_percent 97% > 85%\n",
		"- 🔴 target_down: terselog 응답 없음\n",
		"terselog http.p95 1.8s, 평소 200ms (지난주 같은 시각) · 24h 평균 250ms",
		"main-db mysql.threads_running 40 (비교 데이터 부족)",
		"2h 전 terselog 이미지 v1.4.1→v1.4.2",
		"2h 전 terselog 배포 v1.4.2 (abc1234)",
		"#31과 비슷함 · 지속 12m — 해결: 커넥션 풀 20→40",
		"#12 (같은 대상, 다른 룰) (해결 메모 없음)",
		"증거 3건 (E1–E3) · 상세: /incident 42",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// Deploy (125m ago) is older than image change (120m): newest first.
	if strings.Index(got, "이미지") > strings.Index(got, "배포") {
		t.Error("changes must be newest first")
	}
}

func TestRenderIncidentNoChanges(t *testing.T) {
	ic := sampleContext()
	ic.Changes = nil
	ic.Similar = nil
	ic.Incident.Impacted = nil
	got := RenderIncident(ic)
	if !strings.Contains(got, "최근 변경: 없음") || strings.Contains(got, "impact:") || strings.Contains(got, "유사") {
		t.Errorf("unexpected:\n%s", got)
	}
}

func TestRenderAnalysis(t *testing.T) {
	a := domain.Analysis{
		Structured:       true,
		Cause:            "main-db 커넥션 풀 고갈",
		Confidence:       domain.ConfidenceHigh,
		Citations:        []domain.Citation{{EvidenceID: "E1", Claim: "커넥션 97%"}, {EvidenceID: "E3", Claim: "#31과 동일 패턴"}},
		Speculations:     []string{"배치 작업 영향 가능"},
		ImmediateActions: []string{"풀 크기 확대"},
		PermanentFixes:   []string{"인덱스 검토 요청"},
	}
	got := RenderAnalysis(a)
	for _, want := range []string{
		"🤖 AI 분석", "원인: main-db 커넥션 풀 고갈", "확신도: 높음",
		"근거:\n- [E1] 커넥션 97%\n- [E3] #31과 동일 패턴",
		"- (추측) 배치 작업 영향 가능", "응급조치:\n- 풀 크기 확대", "근본 수정:\n- 인덱스 검토 요청",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	ins := RenderAnalysis(domain.Analysis{Structured: true, Insufficient: true, Confidence: domain.ConfidenceLow, NextChecks: []string{"slow log 확인"}})
	if !strings.Contains(ins, "판단 어려움") || !strings.Contains(ins, "확신도: 낮음") || !strings.Contains(ins, "추가로 확인할 것:\n- slow log 확인") {
		t.Errorf("insufficient:\n%s", ins)
	}

	raw := RenderAnalysis(domain.Analysis{Structured: false, RawText: strings.Repeat("가", 3000)})
	if !strings.Contains(raw, "구조화 실패") || len([]rune(raw)) > maxRawText+40 {
		t.Errorf("raw fallback wrong (len %d)", len([]rune(raw)))
	}

	if RenderAnalysis(domain.Analysis{Disabled: true}) != "" {
		t.Error("disabled analysis must render empty")
	}
	if !strings.Contains(RenderAnalysis(domain.Analysis{Structured: true, Confidence: domain.ConfidenceMedium, Cause: "x"}), "확신도: 중간") {
		t.Error("medium confidence label")
	}
}

func TestRenderRecovery(t *testing.T) {
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	end := start.Add(65 * time.Minute)
	inc := domain.Incident{ID: 42, RootCause: "main-db", Impacted: []string{"terselog"}, StartedAt: start, ResolvedAt: &end}
	got := RenderRecovery(inc, false)
	for _, want := range []string{"✅ 복구 #42", "root cause: main-db / impact: terselog", "지속 시간: 1h 5m", "/resolve 42 <메모>"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(RenderRecovery(inc, true), "/resolve") {
		t.Error("hint must be omitted when a note exists")
	}
}

func TestRenderRecoveryNoData(t *testing.T) {
	cleared := domain.AlertEvent{State: domain.AlertResolved, Rule: "disk_full", Target: "web", Labels: map[string]string{"path": "/data"}, NoData: true}
	recovered := domain.AlertEvent{State: domain.AlertResolved, Rule: "cpu_high", Target: "web"}

	got := RenderRecovery(domain.Incident{ID: 7, RootCause: "web", Alerts: []domain.AlertEvent{cleared, recovered}}, false)
	if !strings.Contains(got, "데이터 없음으로 해제: disk_full(web{path=/data}) —") {
		t.Errorf("no-data alert not named in %s", got)
	}
	if got := RenderRecovery(domain.Incident{ID: 7, RootCause: "web", Alerts: []domain.AlertEvent{recovered}}, false); strings.Contains(got, "데이터 없음") {
		t.Errorf("real recovery marked as no data: %s", got)
	}

	many := slices.Repeat([]domain.AlertEvent{cleared}, maxNoDataAlerts+2)
	if got := RenderRecovery(domain.Incident{ID: 7, RootCause: "web", Alerts: many}, false); !strings.Contains(got, "외 2건") || strings.Count(got, "disk_full") != maxNoDataAlerts {
		t.Errorf("list not bounded: %s", got)
	}
}

func TestFormatHelpers(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := map[string]string{
		RelTime(now.Add(-30*time.Second), now): "방금",
		RelTime(now.Add(-5*time.Minute), now):  "5m 전",
		RelTime(now.Add(-3*24*time.Hour), now): "3d 전",
		FormatValue(1536, "bytes"):             "1.5KB",
		FormatValue(85.25, "%"):                "85.25%",
		FormatValue(0.2, ""):                   "0.2",
		FormatDuration(26 * time.Hour):         "1d 2h",
		DescribeChange(domain.ChangeEvent{Target: "app", Kind: domain.ChangeConfigChange, Detail: map[string]string{"path": "/etc/app.yml"}}):   "app 설정 파일 변경 /etc/app.yml",
		DescribeChange(domain.ChangeEvent{Target: "app", Kind: domain.ChangeContainerRestart, Detail: map[string]string{"container": "app-1"}}): "app 컨테이너 재시작 (app-1)",
		DescribeChange(domain.ChangeEvent{Target: "db", Kind: domain.ChangeProcessRestart}):                                                     "db 프로세스 재시작",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q want %q", got, want)
		}
	}
}

func TestRenderEvidence(t *testing.T) {
	ic := domain.IncidentContext{Evidence: []domain.EvidenceItem{
		{ID: "E1", Kind: domain.EvidenceRule, Summary: "a"},
		{ID: "E2", Kind: domain.EvidenceChange, Summary: "b"},
		{ID: "E3", Kind: domain.EvidenceLog, Summary: "c"},
	}}
	got := RenderEvidence(ic, 2)
	if !strings.Contains(got, "E1 [rule] a") || !strings.Contains(got, "외 1건") || strings.Contains(got, "E3") {
		t.Errorf("got %s", got)
	}
}

func TestRenderAnalysisCapsLength(t *testing.T) {
	big := domain.Analysis{Structured: true, Cause: strings.Repeat("원", 5000), Confidence: domain.ConfidenceLow,
		ImmediateActions: []string{strings.Repeat("x", 3000)}}
	got := RenderAnalysis(big)
	if n := utf8.RuneCountInString(got); n > maxAnalysisRunes {
		t.Fatalf("rendered %d runes, cap %d", n, maxAnalysisRunes)
	}
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "…") || !strings.HasPrefix(got, "🤖 AI 분석\n원인: 원원") {
		t.Errorf("cut output malformed: %q…", got[:40])
	}
	raw := RenderAnalysis(domain.Analysis{RawText: strings.Repeat("가", 5000)})
	if n := utf8.RuneCountInString(raw); n > maxAnalysisRunes {
		t.Errorf("raw fallback %d runes", n)
	}
	small := domain.Analysis{Structured: true, Cause: "c", Confidence: domain.ConfidenceHigh}
	if got := RenderAnalysis(small); strings.HasSuffix(got, "…") {
		t.Errorf("short analysis must not be cut: %q", got)
	}
}

func TestRenderAnalysisInsufficientCause(t *testing.T) {
	dup := RenderAnalysis(domain.Analysis{Structured: true, Insufficient: true, Cause: "판단 어려움", Confidence: domain.ConfidenceLow})
	if strings.Contains(dup, "원인 후보") {
		t.Errorf("cause equal to the heading must not repeat:\n%s", dup)
	}
	cand := RenderAnalysis(domain.Analysis{Structured: true, Insufficient: true, Cause: "디스크 고갈 가능성", Confidence: domain.ConfidenceLow})
	if !strings.Contains(cand, "원인 후보: 디스크 고갈 가능성") {
		t.Errorf("candidate cause missing:\n%s", cand)
	}
	if empty := RenderAnalysis(domain.Analysis{RawText: "  "}); !strings.Contains(empty, "(응답 없음)") {
		t.Errorf("empty raw text: %q", empty)
	}
}

func TestFormatAlertKorean(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		ev   domain.AlertEvent
		want string
	}{
		{"threshold with labels and for", domain.AlertEvent{State: domain.AlertFiring, Rule: "disk_almost_full", Target: "host", Labels: map[string]string{"path": "/data"},
			Signal: "threshold", Metric: "disk.used_percent", Value: 95, Op: ">", Threshold: 90, Severity: domain.SeverityCritical,
			Since: t0, At: t0.Add(5 * time.Minute), Message: "[critical] disk_almost_full on host{path=/data}: disk.used_percent 95 > 90 for 5m0s"},
			"🔴 disk_almost_full: host{path=/data} disk.used_percent 95% > 90% (5분 지속)"},
		{"warning, no unit, no duration", domain.AlertEvent{State: domain.AlertFiring, Rule: "slow", Target: "main-db", Metric: "mysql.threads_running", Value: 40.5, Op: ">=", Threshold: 30, Severity: domain.SeverityWarning},
			"🟡 slow: main-db mysql.threads_running 40.5 >= 30"},
		{"resolved because data stopped", domain.AlertEvent{State: domain.AlertResolved, Rule: "tls_cert_expiring", Target: "web", Labels: map[string]string{"host": "old.example.com"},
			Metric: domain.MetricTLSCertDaysLeft, Value: 12, Op: "<", Threshold: 14, Since: t0, At: t0.Add(2 * time.Hour), NoData: true},
			"✅ tls_cert_expiring: web{host=old.example.com} http.tls_cert_days_left 12 < 14 (데이터 없음으로 해제, 2시간 지속)"},
		{"down", domain.AlertEvent{State: domain.AlertFiring, Rule: "target_down", Target: "terselog", Signal: "down", Metric: domain.MetricUp, Since: t0, At: t0.Add(90 * time.Second)},
			"🔴 target_down: terselog 응답 없음 (1분 지속)"},
		{"resolved", domain.AlertEvent{State: domain.AlertResolved, Rule: "disk_almost_full", Target: "host", Labels: map[string]string{"path": "/"},
			Metric: "disk.used_percent", Value: 95, Op: ">", Threshold: 90, Since: t0, At: t0.Add(72 * time.Minute)},
			"✅ disk_almost_full: host{path=/} disk.used_percent 95% > 90% (복구됨, 1시간 12분 지속)"},
		{"resolved without times", domain.AlertEvent{State: domain.AlertResolved, Rule: "r", Target: "web", Metric: domain.MetricUp, Signal: "down"},
			"✅ r: web 응답 없음 (복구됨)"},
		{"log errors", domain.AlertEvent{State: domain.AlertFiring, Rule: "app_errors", Target: "terselog", Signal: "log_error", Metric: domain.MetricLogErrors, Value: 12, Op: ">", Threshold: 5, Since: t0, At: t0.Add(30 * time.Second)},
			"🔴 app_errors: terselog log.errors 12 > 5 (30초 지속)"},
		{"no op", domain.AlertEvent{Rule: "r", Target: "web", Metric: "m", Value: 3, Threshold: 2},
			"🔴 r: web m 3 (임계 2)"},
		{"no metric ignores English message", domain.AlertEvent{Rule: "r", Target: "web", Message: "[critical] r on web: something"},
			"🔴 r: web"},
	} {
		if got := FormatAlert(tc.ev); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

func TestFormatDurationKO(t *testing.T) {
	for d, want := range map[time.Duration]string{
		45 * time.Second: "45초", 5 * time.Minute: "5분", time.Hour: "1시간", 65 * time.Minute: "1시간 5분",
		48 * time.Hour: "2일", 51 * time.Hour: "2일 3시간",
	} {
		if got := formatDurationKO(d); got != want {
			t.Errorf("formatDurationKO(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestRenderReminder(t *testing.T) {
	at := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	inc := domain.Incident{ID: 42, RootCause: "main-db", Impacted: []string{"terselog"}}
	conn := domain.AlertEvent{Rule: "db_conn", Target: "main-db", Metric: "mysql.connections_usage_percent", Value: 97, Threshold: 85, Op: ">", At: at.Add(-time.Hour)}
	app := domain.AlertEvent{Rule: "target_down", Target: "terselog", Signal: "down", Metric: domain.MetricUp, At: at}

	got := RenderReminder(inc, 2*time.Hour+30*time.Second, []domain.AlertEvent{app, conn}, false)
	want := "⏰ #42 2시간째 지속 중 — 원인: main-db (영향: terselog) · 현재: mysql.connections_usage_percent 97% > 85% 외 1건\n해결 방법을 남겨 주세요: /resolve 42 <메모>"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}

	// Resolution exists: no hint. Only an impact alert: its target is shown.
	inc2 := domain.Incident{ID: 7, RootCause: "main-db"}
	if got := RenderReminder(inc2, 4*time.Hour+10*time.Minute, []domain.AlertEvent{app}, true); got != "⏰ #7 4시간 10분째 지속 중 — 원인: main-db · 현재: terselog 응답 없음" {
		t.Fatalf("got %q", got)
	}

	// Labelled root-cause alert shows target+labels; no active alerts: no "현재".
	disk := domain.AlertEvent{Rule: "disk", Target: "main-db", Labels: map[string]string{"path": "/data"}, Metric: "disk.used_percent", Value: 95, Threshold: 90, Op: ">"}
	if got := RenderReminder(inc2, 26*time.Hour, []domain.AlertEvent{disk}, true); got != "⏰ #7 1일 2시간째 지속 중 — 원인: main-db · 현재: main-db{path=/data} disk.used_percent 95% > 90%" {
		t.Fatalf("got %q", got)
	}
	if got := RenderReminder(inc2, 30*time.Minute, nil, true); got != "⏰ #7 30분째 지속 중 — 원인: main-db" {
		t.Fatalf("got %q", got)
	}
}
