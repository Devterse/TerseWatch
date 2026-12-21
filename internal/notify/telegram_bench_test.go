package notify

import (
	"strings"
	"testing"
)

// benchMsg is a ~3600-rune Korean alert, longer than one Telegram message
// once the UTF-16 length is checked.
var benchMsg = strings.Repeat("인시던트 root cause: main-db 평소 대비 p95 1.8s\n", 90)

func BenchmarkTruncateText(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = TruncateText(benchMsg, MaxMessageLen)
	}
}

func BenchmarkUTF16Len(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = utf16Len(benchMsg)
	}
}
