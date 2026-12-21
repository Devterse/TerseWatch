package mysql

import "testing"

// truncate keeps n runes and then appends "…" (n+1 runes when cut); pin the
// exact output so the textutil-based helper keeps the old behaviour.
func TestTruncate(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 3, "abc"},
		{"abcd", 3, "abc…"},
		{"가나다라", 2, "가나…"},
		{"", 2, ""},
		{"ab", 0, "…"},
	}
	for _, c := range cases {
		if got := truncate(c.in, c.n); got != c.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}
