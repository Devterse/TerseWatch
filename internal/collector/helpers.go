package collector

// BoolPtr returns a pointer to b (for domain.CollectResult.Up).
func BoolPtr(b bool) *bool { return &b }

// ClampConns limits a target connection budget to 1..2 (CLAUDE.md hard
// rule). Config validation already enforces it; collectors clamp again as
// defence in depth.
func ClampConns(n int) int {
	return min(max(n, 1), 2)
}
