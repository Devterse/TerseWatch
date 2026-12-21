package httpcollector

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestSummariseHealthKoreanComponent pins that long non-ASCII component
// names and statuses are cut on a rune boundary (valid UTF-8, at most the
// byte limit) while ASCII output is unchanged.
func TestSummariseHealthKoreanComponent(t *testing.T) {
	long := strings.Repeat("결제", 20) // 120 bytes, cut at 64 bytes = 21 runes (63 bytes)
	h := healthResponse{Status: "DOWN", Components: map[string]healthResponse{
		long: {Status: "상태불명상태불명"}, // 24 bytes, cut at 16 = 5 runes (15 bytes)
		"db": {Status: "UP"},
	}}
	got := summariseHealth(h)
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8: %q", got)
	}
	want := "actuator health DOWN (" + strings.Repeat("결제", 10) + "결" + "=" + "상태불명상" + ", db=UP)"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	ascii := strings.Repeat("a", 70)
	got = summariseHealth(healthResponse{Status: "OUT_OF_SERVICE_LONG_STATUS", Components: map[string]healthResponse{ascii: {Status: "DOWN"}}})
	if want := "actuator health OUT_OF_SERVICE_L (" + strings.Repeat("a", 64) + "=DOWN)"; got != want {
		t.Fatalf("ascii: got %q want %q", got, want)
	}
}
