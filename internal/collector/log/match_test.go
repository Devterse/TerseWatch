package logcollector

import (
	"regexp"
	"testing"
)

func TestRequiredLiteral(t *testing.T) {
	cases := []struct {
		expr string
		want string // "" = no prefilter
	}{
		{`\bERROR\b`, "ERROR"},
		{`ERROR`, "ERROR"},
		{`^FATAL:`, "FATAL:"},
		{`(\bERROR\b)`, "ERROR"},
		{`x*Exception in thread`, "Exception in thread"},
		{`level=(error|fatal)`, "level="},
		{`(?i)error`, ""},
		{`ERROR|FATAL`, ""},
		{`\d+ms`, "ms"},
		{`.*`, ""},
		{`[A-Z]+`, ""},
		{`오류`, "오류"},
		{`\x{FFFD}`, ""},
		{`(`, ""}, // invalid: compile reports it, prefilter just disabled
	}
	for _, c := range cases {
		if got := string(requiredLiteral(c.expr)); got != c.want {
			t.Errorf("requiredLiteral(%q) = %q, want %q", c.expr, got, c.want)
		}
	}
}

// TestMatchSemanticsUnchanged checks that the literal prefilter never changes
// the result of plain regexp matching.
func TestMatchSemanticsUnchanged(t *testing.T) {
	cases := []struct {
		patterns []string
		line     string
		want     bool
	}{
		{nil, "2026 ERROR boom", true},
		{nil, "2026 XERROR boom", false}, // \b keeps exact semantics
		{nil, "2026 ERRORS boom", false}, // \b on the right too
		{nil, "2026 error boom", false},  // case-sensitive
		{nil, "2026 ERROR", true},        // at end of line
		{nil, "ERROR: x", true},          // at start of line
		{[]string{`(?i)error`}, "an Error here", true},
		{[]string{`(?i)error`}, "fine", false},
		{[]string{`[A-Z]{5}!`}, "ABCDE!", true}, // no literal: regexp only
		{[]string{`[A-Z]{5}!`}, "abcde!", false},
		{[]string{`\bWARN\b`, `Exception`}, "java.lang.NullPointerException", true},
		{[]string{`\bWARN\b`, `Exception`}, "WARN disk", true},
		{[]string{`\bWARN\b`, `Exception`}, "WARNING disk", false},
		{[]string{`level=(error|fatal)`}, "level=fatal msg=x", true},
		{[]string{`level=(error|fatal)`}, "level=info msg=error", false},
		{[]string{`\x{FFFD}`}, "bad \xff byte", true}, // invalid UTF-8 matches U+FFFD
		{[]string{`오류`}, "결제 오류 발생", true},
		{[]string{`오류`}, "결제 성공", false},
	}
	for _, c := range cases {
		col, err := newCollector("t", "/nonexistent", c.patterns, 0)
		if err != nil {
			t.Fatal(err)
		}
		got := col.match([]byte(c.line))
		if got != c.want {
			t.Errorf("patterns %q line %q: match = %v, want %v", c.patterns, c.line, got, c.want)
		}
		// Cross-check against plain regexp matching.
		ps := c.patterns
		if len(ps) == 0 {
			ps = []string{`\bERROR\b`}
		}
		plain := false
		for _, p := range ps {
			plain = plain || regexp.MustCompile(p).MatchString(c.line)
		}
		if got != plain {
			t.Errorf("patterns %q line %q: prefiltered %v != regexp %v", c.patterns, c.line, got, plain)
		}
	}
}

func TestClip(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 5, "hello"},
		{"hello", 3, "hel…"},
		{"한국어", 4, "한…"}, // backs off to a rune boundary
		{"한국어", 6, "한국…"},
		{"", 3, ""},
	}
	for _, c := range cases {
		if got := clip(c.in, c.n); got != c.want {
			t.Errorf("clip(%q,%d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}
