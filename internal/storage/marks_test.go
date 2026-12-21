package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestLastNotifiedRoundTripAndUpsert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tw.db")
	ctx := context.Background()
	s, err := Open(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	at, err := s.LastNotified(ctx, "never")
	if err != nil || !at.IsZero() {
		t.Fatalf("never = %v, %v; want zero", at, err)
	}
	local := time.Date(2026, 12, 1, 19, 0, 0, 123_456_789, time.FixedZone("KST", 9*3600))
	if err := s.SetLastNotified(ctx, "ew:disk:/", local); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLastNotified(ctx, "ew:mem", t0); err != nil {
		t.Fatal(err)
	}
	got, err := s.LastNotified(ctx, "ew:disk:/")
	if err != nil || !got.Equal(local.Truncate(time.Millisecond)) || got.Location() != time.UTC {
		t.Fatalf("round trip = %v, %v", got, err)
	}
	// upsert: later and earlier times both replace
	if err := s.SetLastNotified(ctx, "ew:disk:/", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LastNotified(ctx, "ew:disk:/"); !got.Equal(t0.Add(time.Hour)) {
		t.Errorf("after upsert = %v", got)
	}
	if n := count(t, s, "notify_marks"); n != 2 {
		t.Errorf("rows = %d, want 2", n)
	}
	// survives restart
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, _ := s.LastNotified(ctx, "ew:mem"); !got.Equal(t0) {
		t.Errorf("after reopen = %v", got)
	}
}

func TestRetentionPrunesNotifyMarks(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := t0.Add(60 * 24 * time.Hour)
	r := domain.DefaultRetention()
	marks := map[string]time.Time{
		"old":      now.Add(-r.Changes - time.Hour),
		"boundary": now.Add(-r.Changes), // not older than the cutoff: kept
		"recent":   now.Add(-time.Hour),
	}
	for k, at := range marks {
		if err := s.SetLastNotified(ctx, k, at); err != nil {
			t.Fatal(err)
		}
	}
	// Changes = 0 keeps marks forever
	keep := r
	keep.Changes = 0
	if err := s.ApplyRetention(ctx, now, keep); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "notify_marks"); n != 3 {
		t.Fatalf("with Changes=0: rows = %d, want 3", n)
	}
	if err := s.ApplyRetention(ctx, now, r); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LastNotified(ctx, "old"); !got.IsZero() {
		t.Errorf("old mark = %v, want pruned", got)
	}
	for _, k := range []string{"boundary", "recent"} {
		if got, _ := s.LastNotified(ctx, k); !got.Equal(marks[k]) {
			t.Errorf("%s mark = %v, want %v", k, got, marks[k])
		}
	}
}
