package domain

import "testing"

func TestAlertKey(t *testing.T) {
	a := AlertKey("disk", "host", map[string]string{"path": "/", "dev": "sda"})
	b := AlertKey("disk", "host", map[string]string{"dev": "sda", "path": "/"})
	if a != b {
		t.Fatalf("label order must not matter: %q vs %q", a, b)
	}
	if a == AlertKey("disk", "host", map[string]string{"path": "/data", "dev": "sda"}) {
		t.Fatal("different labels must give different keys")
	}
	if AlertKey("disk", "host", nil) != AlertKey("disk", "host", map[string]string{}) {
		t.Fatal("nil and empty labels must be equal")
	}
	if AlertKey("a", "bc", nil) == AlertKey("ab", "c", nil) {
		t.Fatal("rule/target boundary must be unambiguous")
	}
	ev := AlertEvent{Rule: "disk", Target: "host", Labels: map[string]string{"path": "/"}}
	if ev.Key() != AlertKey("disk", "host", ev.Labels) {
		t.Fatal("Key() must equal AlertKey")
	}
}

func TestConfidenceKorean(t *testing.T) {
	cases := map[Confidence]string{ConfidenceHigh: "높음", ConfidenceMedium: "중간", ConfidenceLow: "낮음", "": "낮음", "bogus": "낮음"}
	for c, want := range cases {
		if got := c.Korean(); got != want {
			t.Errorf("Confidence(%q).Korean() = %q, want %q", c, got, want)
		}
	}
}

func TestCollectResultEmpty(t *testing.T) {
	up := true
	for _, tc := range []struct {
		r    CollectResult
		want bool
	}{
		{CollectResult{}, true},
		{CollectResult{Target: "x"}, true},
		{CollectResult{Up: &up}, false},
		{CollectResult{Metrics: []Metric{{Name: "m"}}}, false},
		{CollectResult{Changes: []ChangeEvent{{Target: "x"}}}, false},
		{CollectResult{Logs: []LogEvent{{}}}, false},
	} {
		if got := tc.r.Empty(); got != tc.want {
			t.Errorf("%+v: Empty()=%v want %v", tc.r, got, tc.want)
		}
	}
}
