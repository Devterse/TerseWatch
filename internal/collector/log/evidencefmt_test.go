package logcollector

import (
	"strings"
	"testing"
	"time"
)

func TestTemplateLine(t *testing.T) {
	last := time.Date(2026, 11, 20, 17, 58, 1, 0, time.FixedZone("KST", 9*3600))
	if got, want := TemplateLine(3, last, "ERROR db timeout"), "[x3, last 2026-11-20T08:58:01Z] ERROR db timeout"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	msg := strings.Repeat("가", 120) // 360 bytes: cut to 100 runes (300 bytes)
	if got, want := TemplateLine(1, last, msg), "[x1, last 2026-11-20T08:58:01Z] "+strings.Repeat("가", 100)+"…"; got != want {
		t.Fatalf("cut: got %q want %q", got, want)
	}
}
