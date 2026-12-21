package httpcollector

import "testing"

func TestHealthSummary(t *testing.T) {
	comps := map[string]string{"redis": "UP", "db": "DOWN", "diskSpace": "UP"}
	if got, want := HealthSummary("DOWN", comps), "actuator health DOWN (db=DOWN, diskSpace=UP, redis=UP)"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got, want := HealthSummary("UP", nil), "actuator health UP"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	h := healthResponse{Status: "DOWN", Components: map[string]healthResponse{"redis": {Status: "UP"}, "db": {Status: "DOWN"}, "diskSpace": {Status: "UP"}}}
	if got := summariseHealth(h); got != HealthSummary("DOWN", comps) {
		t.Fatalf("snapshot summary %q", got)
	}
}
