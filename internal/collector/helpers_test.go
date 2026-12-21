package collector

import "testing"

func TestClampConns(t *testing.T) {
	for in, want := range map[int]int{-1: 1, 0: 1, 1: 1, 2: 2, 3: 2, 100: 2} {
		if got := ClampConns(in); got != want {
			t.Errorf("ClampConns(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestBoolPtr(t *testing.T) {
	if p := BoolPtr(true); p == nil || !*p {
		t.Fatal("BoolPtr(true)")
	}
	if p := BoolPtr(false); p == nil || *p {
		t.Fatal("BoolPtr(false)")
	}
}
