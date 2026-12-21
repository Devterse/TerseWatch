package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestIncidentCRUD(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	inc := domain.Incident{
		Signature: domain.IncidentSignature{RootCause: "main-db", Rule: "db_down", Signal: "down"},
		RootCause: "main-db",
		Impacted:  []string{"terselog"},
		Severity:  domain.SeverityCritical,
		Summary:   "main-db down",
		StartedAt: t0,
		Alerts:    []domain.AlertEvent{{State: domain.AlertFiring, Rule: "db_down", Target: "main-db", Signal: "down", Since: t0, At: t0}},
		Messages:  []domain.MessageRef{{Channel: "telegram", ChatID: 1, MessageID: 10}},
	}
	id, err := s.CreateIncident(ctx, inc)
	if err != nil || id <= 0 {
		t.Fatalf("CreateIncident = %d, %v", id, err)
	}
	got, err := s.GetIncident(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.IncidentOpen || got.Signature != inc.Signature || len(got.Impacted) != 1 ||
		len(got.Alerts) != 1 || got.Alerts[0].Rule != "db_down" || len(got.Messages) != 1 || got.Messages[0].MessageID != 10 ||
		!got.StartedAt.Equal(t0) || got.ResolvedAt != nil {
		t.Fatalf("GetIncident = %+v", got)
	}
	open, err := s.OpenIncidents(ctx)
	if err != nil || len(open) != 1 || len(open[0].Alerts) != 1 {
		t.Fatalf("OpenIncidents = %+v, %v", open, err)
	}

	end := t0.Add(10 * time.Minute)
	got.Status = domain.IncidentResolved
	got.ResolvedAt = &end
	got.Alerts = append(got.Alerts, domain.AlertEvent{State: domain.AlertResolved, Rule: "db_down", Target: "main-db"})
	got.Messages = append(got.Messages, domain.MessageRef{Channel: "telegram", ChatID: 2, MessageID: 11})
	if err := s.UpdateIncident(ctx, got); err != nil {
		t.Fatal(err)
	}
	again, err := s.GetIncident(ctx, id)
	if err != nil || again.Status != domain.IncidentResolved || again.ResolvedAt == nil || !again.ResolvedAt.Equal(end) ||
		len(again.Alerts) != 2 || len(again.Messages) != 2 {
		t.Fatalf("after update = %+v, %v", again, err)
	}
	if open, _ := s.OpenIncidents(ctx); len(open) != 0 {
		t.Errorf("open after resolve = %+v", open)
	}

	if _, err := s.GetIncident(ctx, 999); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetIncident missing err = %v", err)
	}
	if err := s.UpdateIncident(ctx, domain.Incident{ID: 999, StartedAt: t0}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("UpdateIncident missing err = %v", err)
	}
}

func TestContextAndResolutions(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id, err := s.CreateIncident(ctx, domain.Incident{RootCause: "r", StartedAt: t0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadContext(ctx, id); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("LoadContext before save err = %v", err)
	}
	ic := domain.IncidentContext{
		Incident:  domain.Incident{ID: id, RootCause: "r"},
		Evidence:  []domain.EvidenceItem{{ID: "E1", Kind: domain.EvidenceRule, Summary: "x"}},
		CreatedAt: t0,
	}
	if err := s.SaveContext(ctx, ic); err != nil {
		t.Fatal(err)
	}
	ic.Evidence = append(ic.Evidence, domain.EvidenceItem{ID: "E2"})
	if err := s.SaveContext(ctx, ic); err != nil { // replace
		t.Fatal(err)
	}
	got, err := s.LoadContext(ctx, id)
	if err != nil || len(got.Evidence) != 2 || got.Evidence[0].ID != "E1" || !got.CreatedAt.Equal(t0) {
		t.Fatalf("LoadContext = %+v, %v", got, err)
	}
	if err := s.SaveContext(ctx, domain.IncidentContext{}); err == nil {
		t.Error("SaveContext without id should fail")
	}

	for i, note := range []string{"first", "second"} {
		if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: id, Note: note, At: t0.Add(time.Duration(i) * time.Minute), ChatID: 7}); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := s.Resolutions(ctx, id)
	if err != nil || len(rs) != 2 || rs[0].Note != "second" || rs[1].Note != "first" || rs[0].ChatID != 7 || rs[0].IncidentID != id {
		t.Fatalf("Resolutions = %+v, %v", rs, err)
	}
	if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: 999, Note: "x"}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("SaveResolution missing incident err = %v", err)
	}
}

func TestUpdateIncidentReplacesChildren(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id, err := s.CreateIncident(ctx, domain.Incident{
		Signature: domain.IncidentSignature{RootCause: "db", Rule: "down"}, StartedAt: t0,
		Impacted: []string{"app"},
		Alerts:   []domain.AlertEvent{{Rule: "a"}, {Rule: "b"}},
		Messages: []domain.MessageRef{{Channel: "telegram", ChatID: 1, MessageID: 10}},
	})
	if err != nil {
		t.Fatal(err)
	}
	inc, err := s.GetIncident(ctx, id)
	if err != nil || inc.RootCause != "db" || inc.Status != domain.IncidentOpen || len(inc.Alerts) != 2 || len(inc.Impacted) != 1 {
		t.Fatalf("created = %+v, %v", inc, err)
	}
	end := t0.Add(time.Hour)
	inc.Alerts = inc.Alerts[1:]
	inc.Messages = nil
	inc.Impacted = nil
	inc.Status = domain.IncidentResolved
	inc.ResolvedAt = &end
	inc.RootCause = ""
	if err := s.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetIncident(ctx, id)
	if len(got.Alerts) != 1 || got.Alerts[0].Rule != "b" || len(got.Messages) != 0 || len(got.Impacted) != 0 ||
		got.RootCause != "db" || got.ResolvedAt == nil || !got.ResolvedAt.Equal(end) {
		t.Errorf("updated = %+v", got)
	}
	if n := count(t, s, "incident_messages"); n != 0 {
		t.Errorf("incident_messages = %d, want 0", n)
	}
}

func TestSaveContextDefaultsAndReplaces(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id, _ := s.CreateIncident(ctx, domain.Incident{RootCause: "db", StartedAt: t0})
	before := time.Now().Add(-time.Second)
	if err := s.SaveContext(ctx, domain.IncidentContext{Incident: domain.Incident{ID: id, Summary: "v1"}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadContext(ctx, id)
	if err != nil || got.Incident.Summary != "v1" || got.CreatedAt.Before(before) {
		t.Fatalf("context = %+v, %v", got, err)
	}
	if err := s.SaveContext(ctx, domain.IncidentContext{Incident: domain.Incident{ID: id, Summary: "v2"}, CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.LoadContext(ctx, id)
	if got.Incident.Summary != "v2" || !got.CreatedAt.Equal(t0) || count(t, s, "incident_context") != 1 {
		t.Errorf("replaced context = %+v", got)
	}
}

// ---------------------------------------------------------------------------
// concurrency
// ---------------------------------------------------------------------------

func TestSimilarIncidents(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	mk := func(root, rule, signal string, start time.Time, dur time.Duration) int64 {
		inc := domain.Incident{RootCause: root, Signature: domain.IncidentSignature{RootCause: root, Rule: rule, Signal: signal}, StartedAt: start}
		if dur > 0 {
			end := start.Add(dur)
			inc.ResolvedAt = &end
			inc.Status = domain.IncidentResolved
		}
		id, err := s.CreateIncident(ctx, inc)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	sigOld := mk("db", "pool", "threshold", t0, 30*time.Minute)              // signature, resolved note
	sigNew := mk("db", "pool", "threshold", t0.Add(24*time.Hour), 0)         // signature, newest, no note
	sigMid := mk("db", "pool", "threshold", t0.Add(12*time.Hour), time.Hour) // signature, no note
	tgt := mk("db", "lock", "threshold", t0.Add(48*time.Hour), time.Minute)  // target only
	_ = mk("other", "pool", "threshold", t0, time.Minute)                    // different root
	current := mk("db", "pool", "threshold", t0.Add(72*time.Hour), 0)

	if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: sigOld, Note: "pool 20->40", At: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: sigOld, Note: "pool 20->50", At: t0.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}

	sig := domain.IncidentSignature{RootCause: "db", Rule: "pool", Signal: "threshold"}
	got, err := s.SimilarIncidents(ctx, sig, current, 10)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs := []int64{sigOld, sigNew, sigMid, tgt}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d similar, want %d: %+v", len(got), len(wantIDs), got)
	}
	for i, id := range wantIDs {
		if got[i].IncidentID != id {
			t.Fatalf("order[%d] = %d, want %d (%+v)", i, got[i].IncidentID, id, got)
		}
	}
	if got[0].Match != domain.MatchSignature || got[0].Resolution != "pool 20->50" || got[0].Duration != 30*time.Minute {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].Duration != 0 || got[1].Resolution != "" {
		t.Errorf("open incident = %+v", got[1])
	}
	if got[3].Match != domain.MatchTargetOnly || got[3].Duration != time.Minute {
		t.Errorf("target-only = %+v", got[3])
	}

	lim, err := s.SimilarIncidents(ctx, sig, current, 0)
	if err != nil || len(lim) != defaultSimilarLimit {
		t.Errorf("default limit = %d, %v", len(lim), err)
	}
	// Signal mismatch => only target-level match.
	other, _ := s.SimilarIncidents(ctx, domain.IncidentSignature{RootCause: "db", Rule: "pool", Signal: "down"}, current, 10)
	for _, o := range other {
		if o.Match != domain.MatchTargetOnly {
			t.Errorf("signal mismatch should be target-only: %+v", o)
		}
	}
	// Deterministic.
	again, _ := s.SimilarIncidents(ctx, sig, current, 10)
	for i := range again {
		if again[i] != got[i] {
			t.Fatalf("non deterministic: %+v vs %+v", again, got)
		}
	}
}

func TestSimilarIncidentsExcludesMerged(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	sig := domain.IncidentSignature{RootCause: "db", Rule: "pool", Signal: "threshold"}
	kept, err := s.CreateIncident(ctx, domain.Incident{RootCause: "db", Signature: sig, StartedAt: t0})
	if err != nil {
		t.Fatal(err)
	}
	merged, err := s.CreateIncident(ctx, domain.Incident{RootCause: "db", Signature: sig, Status: domain.IncidentMerged, StartedAt: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	// merged status round-trips
	got, err := s.GetIncident(ctx, merged)
	if err != nil || got.Status != domain.IncidentMerged {
		t.Fatalf("merged incident = %+v, %v", got, err)
	}
	// an incident merged later via UpdateIncident is excluded too
	later, _ := s.CreateIncident(ctx, domain.Incident{RootCause: "db", Signature: sig, StartedAt: t0.Add(2 * time.Hour)})
	li, _ := s.GetIncident(ctx, later)
	li.Status = domain.IncidentMerged
	if err := s.UpdateIncident(ctx, li); err != nil {
		t.Fatal(err)
	}
	if li2, _ := s.GetIncident(ctx, later); li2.Status != domain.IncidentMerged {
		t.Fatalf("status after update = %q", li2.Status)
	}
	current, _ := s.CreateIncident(ctx, domain.Incident{RootCause: "db", Signature: sig, StartedAt: t0.Add(3 * time.Hour)})
	sim, err := s.SimilarIncidents(ctx, sig, current, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(sim) != 1 || sim[0].IncidentID != kept {
		t.Fatalf("similar = %+v, want only #%d", sim, kept)
	}
	if open, _ := s.OpenIncidents(ctx); len(open) != 2 {
		t.Errorf("open incidents = %d, want 2 (merged excluded)", len(open))
	}
}

func TestSimilarIncidentsDurationAndLatestNote(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	sig := domain.IncidentSignature{RootCause: "db", Rule: "pool"}
	end := t0.Add(90 * time.Minute)
	past, _ := s.CreateIncident(ctx, domain.Incident{Signature: sig, StartedAt: t0, ResolvedAt: &end, Status: domain.IncidentResolved})
	for i, note := range []string{"old fix", "new fix"} {
		if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: past, Note: note, At: end.Add(time.Duration(i) * time.Minute), ChatID: 1}); err != nil {
			t.Fatal(err)
		}
	}
	// SaveResolution defaults At to now
	if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: past, Note: "latest"}); err != nil {
		t.Fatal(err)
	}
	open, _ := s.CreateIncident(ctx, domain.Incident{Signature: sig, StartedAt: t0.Add(2 * time.Hour)})
	sim, err := s.SimilarIncidents(ctx, sig, 0, 0)
	if err != nil || len(sim) != 2 {
		t.Fatalf("similar = %+v, %v", sim, err)
	}
	// resolved-with-note ranks above the newer open one without a note
	if sim[0].IncidentID != past || sim[0].Duration != 90*time.Minute || sim[0].Resolution != "latest" || sim[0].Match != domain.MatchSignature {
		t.Errorf("first = %+v", sim[0])
	}
	if sim[1].IncidentID != open || sim[1].Duration != 0 || sim[1].Resolution != "" {
		t.Errorf("second = %+v", sim[1])
	}
	rs, _ := s.Resolutions(ctx, past)
	if len(rs) != 3 || rs[0].Note != "latest" || rs[2].Note != "old fix" || rs[2].ChatID != 1 {
		t.Errorf("resolutions = %+v", rs)
	}
}
