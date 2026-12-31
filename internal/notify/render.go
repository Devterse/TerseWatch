package notify

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

// Render limits keep the first alert compact.
const (
	maxRenderAlerts  = 5
	maxRenderChanges = 5
	maxRenderBase    = 4
	maxRenderSimilar = 3
	maxRawText       = 1500
	maxNoteRunes     = 120
	// maxAnalysisRunes caps the whole rendered AI analysis so that, appended
	// to the first alert, it stays well inside Telegram's 4096-unit limit.
	maxAnalysisRunes = 2000
)

// insufficientCause is the cause text the model is told to give when the
// evidence is not enough; it duplicates the "판단 어려움" heading.
const insufficientCause = "판단 어려움"

// RenderIncident renders the rule-based first alert (Korean, plain text).
// Relative times are computed against ic.CreatedAt (falls back to
// Incident.StartedAt), so the output is deterministic.
func RenderIncident(ic domain.IncidentContext) string {
	inc := ic.Incident
	ref := ic.CreatedAt
	if ref.IsZero() {
		ref = inc.StartedAt
	}
	var b strings.Builder
	icon := "🚨"
	if inc.Severity == domain.SeverityWarning {
		icon = "⚠️"
	}
	fmt.Fprintf(&b, "%s 인시던트 #%d [%s]\n", icon, inc.ID, severityKO(inc.Severity))
	b.WriteString(RootImpactLine(inc))
	b.WriteByte('\n')

	if len(inc.Alerts) > 0 {
		b.WriteString("\n발생 룰:\n")
		for i, a := range inc.Alerts {
			if i == maxRenderAlerts {
				fmt.Fprintf(&b, "- 외 %d건\n", len(inc.Alerts)-i)
				break
			}
			b.WriteString("- ")
			b.WriteString(FormatAlert(a))
			b.WriteByte('\n')
		}
	}

	if len(ic.Baselines) > 0 {
		b.WriteString("\n평소 대비:\n")
		for i, bl := range ic.Baselines {
			if i == maxRenderBase {
				break
			}
			b.WriteString("- ")
			b.WriteString(FormatBaseline(bl))
			b.WriteByte('\n')
		}
	}

	if len(ic.Changes) > 0 {
		b.WriteString("\n최근 변경:\n")
		changes := append([]domain.ChangeEvent(nil), ic.Changes...)
		sort.SliceStable(changes, func(i, j int) bool { return changes[i].At.After(changes[j].At) })
		for i, c := range changes {
			if i == maxRenderChanges {
				fmt.Fprintf(&b, "- 외 %d건\n", len(changes)-i)
				break
			}
			b.WriteString("- ")
			b.WriteString(FormatChange(c, ref))
			b.WriteByte('\n')
		}
	} else {
		b.WriteString("\n최근 변경: 없음\n")
	}

	if len(ic.Similar) > 0 {
		b.WriteString("\n유사 인시던트:\n")
		for i, s := range ic.Similar {
			if i == maxRenderSimilar {
				break
			}
			b.WriteString("- ")
			b.WriteString(FormatSimilar(s))
			b.WriteByte('\n')
		}
	}

	if n := len(ic.Evidence); n > 0 {
		fmt.Fprintf(&b, "\n증거 %d건 (E1–E%d) · 상세: /incident %d", n, n, inc.ID)
	} else {
		fmt.Fprintf(&b, "\n상세: /incident %d", inc.ID)
	}
	return b.String()
}

// RootImpactLine renders "root cause: main-db / impact: terselog".
func RootImpactLine(inc domain.Incident) string {
	s := "root cause: " + inc.RootCause
	if len(inc.Impacted) > 0 {
		s += " / impact: " + strings.Join(inc.Impacted, ", ")
	}
	return s
}

// FormatAlert renders one alert in Korean from its fields (never from the
// English AlertEvent.Message, which is kept for logs):
//
//	🔴 disk_almost_full: host{path=/data} disk.used_percent 95% > 90% (5분 지속)
//	🔴 target_down: terselog 응답 없음 (1분 지속)
//	✅ disk_almost_full: host{path=/data} disk.used_percent 95% > 90% (복구됨, 12분 지속)
//
// The icon is 🔴 for critical, 🟡 for warning and ✅ once resolved. The
// duration is At−Since: how long the condition had held when the alert fired,
// or how long the incident lasted when it resolved; it is left out when
// unknown. A "percent" metric shows its value and threshold with "%".
func FormatAlert(a domain.AlertEvent) string {
	var b strings.Builder
	b.WriteString(alertIcon(a))
	b.WriteByte(' ')
	b.WriteString(a.Rule)
	b.WriteString(": ")
	b.WriteString(a.Target)
	b.WriteString(FormatLabels(a.Labels))
	if c := alertCondition(a); c != "" {
		b.WriteString(" " + c)
	}
	var notes []string
	if a.State == domain.AlertResolved {
		if a.NoData {
			notes = append(notes, "데이터 없음으로 해제")
		} else {
			notes = append(notes, "복구됨")
		}
	}
	if !a.Since.IsZero() && a.At.After(a.Since) {
		notes = append(notes, formatDurationKO(a.At.Sub(a.Since))+" 지속")
	}
	if len(notes) > 0 {
		b.WriteString(" (" + strings.Join(notes, ", ") + ")")
	}
	return b.String()
}

// alertCondition renders the condition of an alert without rule, target or
// labels: "응답 없음", "mysql.connections_usage_percent 97% > 85%" or
// "x 3 (임계 5)"; "" when the alert has neither a down signal nor a metric.
func alertCondition(a domain.AlertEvent) string {
	switch {
	case a.Signal == "down" || a.Metric == domain.MetricUp:
		return "응답 없음"
	case a.Metric != "":
		unit := ""
		if strings.HasSuffix(a.Metric, "percent") {
			unit = "%"
		}
		s := a.Metric + " " + FormatValue(a.Value, unit)
		if a.Op != "" {
			return s + " " + a.Op + " " + FormatValue(a.Threshold, unit)
		}
		return s + " (임계 " + FormatValue(a.Threshold, unit) + ")"
	default:
		return ""
	}
}

// RenderReminder renders the "still ongoing" reminder of an open incident:
//
//	⏰ #42 2시간째 지속 중 — 원인: main-db (영향: terselog) · 현재: mysql.connections_usage_percent 97% > 85%
//	해결 방법을 남겨 주세요: /resolve 42 <메모>
//
// elapsed is how long the incident has been open (shown in whole minutes).
// active are the incident's firing alerts with their latest values (the
// incident manager passes only confirmed alerts, with Value/At refreshed from
// the newest stored sample of each series); the one
// shown under "현재" is a root-cause alert if there is one, then the most
// recently updated, and the rest are counted ("외 N건"). Its target and
// labels are shown unless it is the root cause without labels. The /resolve
// hint is added only when the incident has no resolution note yet.
func RenderReminder(inc domain.Incident, elapsed time.Duration, active []domain.AlertEvent, hasResolution bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "⏰ #%d %s째 지속 중 — 원인: %s", inc.ID, formatDurationKO(max(elapsed, 0).Truncate(time.Minute)), inc.RootCause)
	if len(inc.Impacted) > 0 {
		fmt.Fprintf(&b, " (영향: %s)", strings.Join(inc.Impacted, ", "))
	}
	if len(active) > 0 {
		cur := slices.Clone(active)
		slices.SortStableFunc(cur, func(x, y domain.AlertEvent) int {
			if xr, yr := x.Target == inc.RootCause, y.Target == inc.RootCause; xr != yr {
				if xr {
					return -1
				}
				return 1
			}
			if c := y.At.Compare(x.At); c != 0 {
				return c
			}
			return strings.Compare(x.Key(), y.Key())
		})
		a := cur[0]
		subject := ""
		if a.Target != inc.RootCause || len(a.Labels) > 0 {
			subject = a.Target + FormatLabels(a.Labels)
		}
		cond := alertCondition(a)
		if cond == "" {
			cond = a.Rule
		}
		b.WriteString(" · 현재: " + strings.TrimSpace(subject+" "+cond))
		if len(cur) > 1 {
			fmt.Fprintf(&b, " 외 %d건", len(cur)-1)
		}
	}
	if !hasResolution {
		fmt.Fprintf(&b, "\n해결 방법을 남겨 주세요: /resolve %d <메모>", inc.ID)
	}
	return b.String()
}

// maxRenderEscalation is how many critical alerts an escalation lists.
const maxRenderEscalation = 5

// RenderEscalation renders the message sent when an incident announced as a
// warning becomes critical:
//
//	🚨 #42 경고에서 심각으로 바뀜
//	root cause: main-db / impact: terselog
//	- 🔴 target_down: main-db 응답 없음 (30초 지속)
//	상세: /incident 42
//
// alerts are the firing critical alerts.
func RenderEscalation(inc domain.Incident, alerts []domain.AlertEvent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🚨 #%d 경고에서 심각으로 바뀜\n%s", inc.ID, RootImpactLine(inc))
	for i, a := range alerts {
		if i == maxRenderEscalation {
			fmt.Fprintf(&b, "\n- 외 %d건", len(alerts)-i)
			break
		}
		b.WriteString("\n- " + FormatAlert(a))
	}
	fmt.Fprintf(&b, "\n상세: /incident %d", inc.ID)
	return b.String()
}

func alertIcon(a domain.AlertEvent) string {
	switch {
	case a.State == domain.AlertResolved:
		return "✅"
	case a.Severity == domain.SeverityWarning:
		return "🟡"
	default:
		return "🔴"
	}
}

// formatDurationKO renders a duration in Korean units: "45초", "5분",
// "1시간 5분", "2일 3시간". Sub-unit remainders are dropped.
func formatDurationKO(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d초", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%d분", int(d/time.Minute))
	case d < 24*time.Hour:
		h, m := int(d/time.Hour), int((d%time.Hour)/time.Minute)
		if m == 0 {
			return fmt.Sprintf("%d시간", h)
		}
		return fmt.Sprintf("%d시간 %d분", h, m)
	default:
		days, h := int(d/(24*time.Hour)), int((d%(24*time.Hour))/time.Hour)
		if h == 0 {
			return fmt.Sprintf("%d일", days)
		}
		return fmt.Sprintf("%d일 %d시간", days, h)
	}
}

// FormatLabels renders labels as "{a=1,b=2}" (sorted), or "" when empty.
func FormatLabels(l map[string]string) string {
	if len(l) == 0 {
		return ""
	}
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+l[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// FormatBaseline renders "main-db p95 1.8s, 평소 0.2s (지난주) · 24h 평균 0.3s".
func FormatBaseline(bl domain.Baseline) string {
	s := fmt.Sprintf("%s %s %s", bl.Target, bl.Metric, FormatValue(bl.Current, bl.Unit))
	switch {
	case bl.LastWeek != nil && bl.Rolling24h != nil:
		s += fmt.Sprintf(", 평소 %s (지난주 같은 시각) · 24h 평균 %s",
			FormatValue(*bl.LastWeek, bl.Unit), FormatValue(*bl.Rolling24h, bl.Unit))
	case bl.LastWeek != nil:
		s += fmt.Sprintf(", 평소 %s (지난주 같은 시각)", FormatValue(*bl.LastWeek, bl.Unit))
	case bl.Rolling24h != nil:
		s += fmt.Sprintf(", 평소 %s (24h 평균)", FormatValue(*bl.Rolling24h, bl.Unit))
	default:
		s += " (비교 데이터 부족)"
	}
	return s
}

// FormatChange renders "2h 전 terselog 이미지 v1.4.1→v1.4.2".
func FormatChange(c domain.ChangeEvent, now time.Time) string {
	return RelTime(c.At, now) + " " + DescribeChange(c)
}

// DescribeChange renders a change without its time.
func DescribeChange(c domain.ChangeEvent) string {
	d := c.Detail
	switch c.Kind {
	case domain.ChangeImageChange:
		oldImg := pick(d, "old_image", "old", "from", "old_tag", "previous")
		newImg := pick(d, "new_image", "new", "to", "new_tag", "image")
		oldImg, newImg = shortenImages(oldImg, newImg)
		if oldImg != "" || newImg != "" {
			return fmt.Sprintf("%s 이미지 %s→%s", c.Target, orQ(oldImg), orQ(newImg))
		}
		return c.Target + " 이미지 변경"
	case domain.ChangeDeploy:
		s := c.Target + " 배포"
		if v := pick(d, "version"); v != "" {
			s += " " + v
		}
		if cm := pick(d, "commit"); cm != "" {
			if len(cm) > 7 {
				cm = cm[:7]
			}
			s += " (" + cm + ")"
		}
		return s
	case domain.ChangeContainerRestart:
		s := c.Target + " 컨테이너 재시작"
		if n := pick(d, "container", "name"); n != "" && n != c.Target {
			s += " (" + n + ")"
		}
		return s
	case domain.ChangeProcessRestart:
		return c.Target + " 프로세스 재시작"
	case domain.ChangeConfigChange:
		s := c.Target + " 설정 파일 변경"
		if p := pick(d, "path", "file"); p != "" {
			s += " " + p
		}
		return s
	default:
		return fmt.Sprintf("%s %s", c.Target, c.Kind)
	}
}

// FormatSimilar renders "#31과 비슷함 — 해결: 커넥션 풀 20→40".
func FormatSimilar(s domain.SimilarIncident) string {
	head := fmt.Sprintf("#%d과 비슷함", s.IncidentID)
	if s.Match == domain.MatchTargetOnly {
		head = fmt.Sprintf("#%d (같은 대상, 다른 룰)", s.IncidentID)
	}
	if s.Duration > 0 {
		head += " · 지속 " + FormatDuration(s.Duration)
	}
	if s.Resolution != "" {
		return head + " — 해결: " + textutil.Truncate(oneLine(s.Resolution), maxNoteRunes)
	}
	return head + " (해결 메모 없음)"
}

// RenderAnalysis renders an AI analysis to be appended to the first alert.
// A disabled analysis renders as "". The result is at most maxAnalysisRunes
// runes (a cut ends with "…").
func RenderAnalysis(a domain.Analysis) string {
	if a.Disabled {
		return ""
	}
	var b strings.Builder
	if !a.Structured {
		b.WriteString("🤖 AI 분석 (구조화 실패)\n")
		raw := strings.TrimSpace(a.RawText)
		if raw == "" {
			raw = "(응답 없음)"
		}
		b.WriteString(textutil.Truncate(raw, maxRawText))
		return b.String()
	}
	if a.Insufficient {
		b.WriteString("🤖 AI 분석: 판단 어려움\n")
		if c := strings.TrimSpace(a.Cause); c != "" && c != insufficientCause {
			b.WriteString("원인 후보: " + a.Cause + "\n")
		}
		b.WriteString("확신도: " + a.Confidence.Korean() + "\n")
	} else {
		b.WriteString("🤖 AI 분석\n")
		b.WriteString("원인: " + orDash(a.Cause) + "\n")
		b.WriteString("확신도: " + a.Confidence.Korean() + "\n")
	}
	if len(a.Citations) > 0 {
		b.WriteString("근거:\n")
		for _, c := range a.Citations {
			fmt.Fprintf(&b, "- [%s] %s\n", c.EvidenceID, c.Claim)
		}
	} else if !a.Insufficient {
		b.WriteString("근거: 인용 가능한 증거 없음\n")
	}
	if len(a.Speculations) > 0 {
		b.WriteString("추측 (증거로 확인되지 않음):\n")
		for _, s := range a.Speculations {
			b.WriteString("- (추측) " + s + "\n")
		}
	}
	writeList(&b, "응급조치", a.ImmediateActions)
	writeList(&b, "근본 수정", a.PermanentFixes)
	if a.Insufficient || len(a.NextChecks) > 0 {
		writeList(&b, "추가로 확인할 것", a.NextChecks)
	}
	return textutil.Truncate(strings.TrimRight(b.String(), "\n"), maxAnalysisRunes)
}

// RenderRecovery renders the recovery notice. It names the alerts that were
// cleared only because their series stopped being reported. Without a
// resolution note it asks the user to record one with /resolve.
func RenderRecovery(inc domain.Incident, hasResolution bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "✅ 복구 #%d — %s", inc.ID, RootImpactLine(inc))
	if inc.ResolvedAt != nil && !inc.StartedAt.IsZero() {
		fmt.Fprintf(&b, "\n지속 시간: %s", FormatDuration(inc.ResolvedAt.Sub(inc.StartedAt)))
	}
	if cleared := noDataAlerts(inc.Alerts); len(cleared) > 0 {
		fmt.Fprintf(&b, "\n⚠️ 데이터 없음으로 해제: %s — 값이 더 들어오지 않아 해제했으며, 실제로 복구됐는지는 확인하지 못했습니다", strings.Join(cleared, ", "))
	}
	if !hasResolution {
		fmt.Fprintf(&b, "\n해결 방법을 남겨 주세요: /resolve %d <메모>", inc.ID)
	}
	return b.String()
}

// maxNoDataAlerts bounds the alerts named in the no-data line of a recovery.
const maxNoDataAlerts = 5

// noDataAlerts names ("rule(target{labels})") the alerts resolved by missing
// data, at most maxNoDataAlerts plus a count of the rest.
func noDataAlerts(alerts []domain.AlertEvent) []string {
	var out []string
	rest := 0
	for _, a := range alerts {
		switch {
		case a.State != domain.AlertResolved || !a.NoData:
		case len(out) == maxNoDataAlerts:
			rest++
		default:
			out = append(out, a.Rule+"("+a.Target+FormatLabels(a.Labels)+")")
		}
	}
	if rest > 0 {
		out = append(out, fmt.Sprintf("외 %d건", rest))
	}
	return out
}

// RenderEvidence lists stored evidence items (for /incident when AI is
// disabled or failed). At most limit items.
func RenderEvidence(ic domain.IncidentContext, limit int) string {
	if len(ic.Evidence) == 0 {
		return "저장된 증거 없음"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "저장된 증거 %d건:\n", len(ic.Evidence))
	for i, e := range ic.Evidence {
		if i == limit {
			fmt.Fprintf(&b, "… 외 %d건", len(ic.Evidence)-i)
			break
		}
		fmt.Fprintf(&b, "%s [%s] %s\n", e.ID, e.Kind, textutil.Truncate(oneLine(e.Summary), 200))
	}
	return strings.TrimRight(b.String(), "\n")
}

// RelTime renders t relative to now: "방금", "5m 전", "2h 전", "3d 전".
func RelTime(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "방금"
	case d < time.Hour:
		return fmt.Sprintf("%dm 전", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh 전", int(d/time.Hour))
	default:
		return fmt.Sprintf("%dd 전", int(d/(24*time.Hour)))
	}
}

// FormatDuration renders a compact duration: "45s", "12m", "1h 5m", "2d 3h".
func FormatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh %dm", h, m)
	default:
		days := int(d / (24 * time.Hour))
		h := int((d % (24 * time.Hour)) / time.Hour)
		if h == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd %dh", days, h)
	}
}

// FormatValue renders a value with its unit in a compact human form.
func FormatValue(v float64, unit string) string {
	switch unit {
	case "ms":
		if math.Abs(v) >= 1000 {
			return trimFloat(v/1000) + "s"
		}
		return trimFloat(v) + "ms"
	case "s", "seconds":
		return trimFloat(v) + "s"
	case "%", "percent":
		return trimFloat(v) + "%"
	case "bytes", "B":
		return humanBytes(v)
	case "", "count":
		return trimFloat(v)
	default:
		return trimFloat(v) + unit
	}
}

func trimFloat(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return fmt.Sprintf("%.0f", v)
	}
	if math.Abs(v) >= 100 {
		return fmt.Sprintf("%.0f", v)
	}
	s := fmt.Sprintf("%.2f", v)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

func humanBytes(v float64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	i := 0
	for math.Abs(v) >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return trimFloat(v) + units[i]
}

func severityKO(s domain.Severity) string {
	if s == domain.SeverityWarning {
		return "경고"
	}
	return "심각"
}

func writeList(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	b.WriteString(title + ":\n")
	for _, it := range items {
		b.WriteString("- " + it + "\n")
	}
}

func pick(d map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(d[k]); v != "" {
			return v
		}
	}
	return ""
}

// shortenImages turns "repo/app:v1.4.1","repo/app:v1.4.2" into "v1.4.1","v1.4.2".
func shortenImages(a, b string) (string, string) {
	ra, ta, okA := splitImage(a)
	rb, tb, okB := splitImage(b)
	if okA && okB && ra == rb {
		return ta, tb
	}
	return a, b
}

func splitImage(s string) (repo, tag string, ok bool) {
	i := strings.LastIndex(s, ":")
	if i <= 0 || strings.Contains(s[i:], "/") {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

func orQ(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
