package ai

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// The collectors' evidence formats are rendered by calling their exported
// formatters (see evalgen_test.go). incident.BuildContext's own summaries are
// unexported, so buildEvalContext and storedLogSummary mirror them; the
// format strings are listed here with their source file, and
// TestIncidentFormatsMirrorSource checks that each still occurs there, so an
// incident format change breaks this test instead of silently de-syncing the
// eval fixtures.

// mirroredFormats maps a source file (relative to internal/ai) to format
// strings that must occur in it verbatim.
var mirroredFormats = map[string][]string{
	"../incident/context.go": {
		`"%s (%s, %s)", notify.DescribeChange(c), c.At.Format(time.RFC3339), notify.RelTime(c.At, now)`,
		`"%s %s %s: %s→%s (min %s / avg %s / max %s, n=%d)"`,
		`span := "최근 " + notify.FormatDuration(win)`,
		`"[%d회, 최근 %s] %s"`,
		`notify.FormatSimilar(s) + " (" + s.StartedAt.Format("2006-01-02 15:04") + ")"`,
		`s += " — " + a.Message`,
		`s += "; depends_on: " + strings.Join(parts, ", ")`,
	},
}

// storedLogSummary mirrors incident recentLogs (store-backed error logs).
func storedLogSummary(count int, hhmmss, msg string) string {
	return fmt.Sprintf("[%d회, 최근 %s] %s", count, hhmmss, msg)
}

func TestIncidentFormatsMirrorSource(t *testing.T) {
	for file, formats := range mirroredFormats {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, f := range formats {
			if !strings.Contains(string(src), f) {
				t.Errorf("%s no longer contains %s: update incidentfmt_test.go/evalgen_test.go and regenerate the eval fixtures (go test -run TestEvalFixturesUpToDate -update-eval-fixtures)", file, f)
			}
		}
	}
}
