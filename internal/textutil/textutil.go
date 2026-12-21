// Package textutil holds small string helpers shared across packages.
package textutil

import "unicode/utf8"

// Ellipsis is appended by Truncate when it cuts a string.
const Ellipsis = "…"

// TruncateRunes returns s cut to at most n runes, never splitting a rune.
// n <= 0 returns "".
func TruncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// Truncate is TruncateRunes that marks a cut with Ellipsis; the result,
// ellipsis included, is at most n runes.
func Truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	if n == 1 {
		return Ellipsis
	}
	return TruncateRunes(s, n-1) + Ellipsis
}

// TruncateBytes returns s cut to at most n bytes, backing off to a UTF-8
// rune boundary so the result is always valid UTF-8. n <= 0 returns "".
func TruncateBytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
