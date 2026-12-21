package textutil

import (
	"testing"
	"unicode/utf8"
)

func TestTruncate(t *testing.T) {
	cases := []struct {
		in           string
		n            int
		runes, trunc string
	}{
		{"hello", 10, "hello", "hello"},
		{"hello", 5, "hello", "hello"},
		{"hello", 3, "hel", "he…"},
		{"한국어입니다", 3, "한국어", "한국…"},
		{"abc", 1, "a", "…"},
		{"abc", 0, "", ""},
		{"", 3, "", ""},
	}
	for _, c := range cases {
		if got := TruncateRunes(c.in, c.n); got != c.runes {
			t.Errorf("TruncateRunes(%q,%d)=%q want %q", c.in, c.n, got, c.runes)
		}
		got := Truncate(c.in, c.n)
		if got != c.trunc {
			t.Errorf("Truncate(%q,%d)=%q want %q", c.in, c.n, got, c.trunc)
		}
		if !utf8.ValidString(got) || utf8.RuneCountInString(got) > max(c.n, 0) {
			t.Errorf("Truncate(%q,%d)=%q invalid or too long", c.in, c.n, got)
		}
	}
}

func TestTruncateBytes(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello", 3, "hel"},
		{"한국어", 3, "한"}, // exact rune boundary
		{"한국어", 4, "한"}, // backs off to boundary
		{"한국어", 2, ""},  // no whole rune fits
		{"a한", 2, "a"},
		{"abc", 0, ""},
	}
	for _, c := range cases {
		got := TruncateBytes(c.in, c.n)
		if got != c.want || !utf8.ValidString(got) || len(got) > max(c.n, 0) {
			t.Errorf("TruncateBytes(%q,%d)=%q want %q", c.in, c.n, got, c.want)
		}
	}
}
