package storage

import (
	"context"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestChangesAndLogs(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	save(t, s, domain.CollectResult{Target: "app", At: t0, Changes: []domain.ChangeEvent{
		{Target: "app", Kind: domain.ChangeDeploy, At: t0.Add(-2 * time.Hour), Detail: map[string]string{"version": "v1.4.2"}},
		{Target: "db", Kind: domain.ChangeProcessRestart, At: t0.Add(-1 * time.Hour)},
		{Kind: domain.ChangeConfigChange}, // defaults: target app, at t0
	}, Logs: []domain.LogEvent{
		{At: t0.Add(-time.Minute), Level: "ERROR", Template: "boom <n>", Message: "boom 1"},
		{At: t0, Level: "ERROR", Template: "boom <n>", Message: "boom 2"},
	}})

	all, err := s.ChangesBetween(ctx, nil, t0.Add(-3*time.Hour), t0)
	if err != nil || len(all) != 3 {
		t.Fatalf("all changes = %+v, %v", all, err)
	}
	if all[0].Kind != domain.ChangeDeploy || all[0].Detail["version"] != "v1.4.2" || all[2].Target != "app" || !all[2].At.Equal(t0) {
		t.Errorf("changes = %+v", all)
	}
	app, err := s.ChangesBetween(ctx, []string{"app"}, t0.Add(-3*time.Hour), t0.Add(-time.Hour))
	if err != nil || len(app) != 1 || app[0].Kind != domain.ChangeDeploy {
		t.Errorf("app changes = %+v, %v", app, err)
	}
	two, err := s.ChangesBetween(ctx, []string{"app", "db"}, t0.Add(-3*time.Hour), t0.Add(-time.Minute))
	if err != nil || len(two) != 2 {
		t.Errorf("app+db changes = %+v, %v", two, err)
	}

	logs, err := s.RecentLogs(ctx, "app", t0.Add(-time.Hour), 10)
	if err != nil || len(logs) != 2 || logs[0].Message != "boom 2" {
		t.Errorf("logs = %+v, %v", logs, err)
	}
	logs, err = s.RecentLogs(ctx, "", t0.Add(-30*time.Second), 0)
	if err != nil || len(logs) != 1 {
		t.Errorf("logs since = %+v, %v", logs, err)
	}
}

// Defect A-D1: a change event saved twice (deploy mark replayed after a
// restart) is stored once.
func TestSaveResultChangeEventsIdempotent(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	at := t0.Add(time.Hour)
	ev := func(detail map[string]string) domain.CollectResult {
		return domain.CollectResult{Target: "terselog", At: at.Add(time.Minute), Changes: []domain.ChangeEvent{
			{Target: "terselog", Kind: domain.ChangeDeploy, At: at, Detail: detail},
		}}
	}
	d1 := map[string]string{"version": "v1.4.2", "commit": "abc123"}
	d2 := map[string]string{"commit": "abc123", "version": "v1.4.2"} // same content, built in another order
	save(t, s, ev(d1))
	save(t, s, ev(d2))
	if n := count(t, s, "changes"); n != 1 {
		t.Fatalf("changes rows = %d, want 1", n)
	}
	got, err := s.ChangesBetween(ctx, []string{"terselog"}, t0, at.Add(time.Hour))
	if err != nil || len(got) != 1 || got[0].Detail["version"] != "v1.4.2" {
		t.Fatalf("ChangesBetween = %+v, %v; want one deploy", got, err)
	}
	// duplicates within one result are dropped too
	r := ev(d1)
	r.Changes = append(r.Changes, r.Changes[0])
	save(t, s, r)
	// a different detail, kind, time or target is a distinct event
	save(t, s, ev(map[string]string{"version": "v1.4.3", "commit": "def456"}))
	save(t, s, domain.CollectResult{Target: "terselog", At: at, Changes: []domain.ChangeEvent{
		{Kind: domain.ChangeDeploy, At: at.Add(time.Millisecond), Detail: d1},
		{Kind: domain.ChangeImageChange, At: at, Detail: d1},
		{Target: "other", Kind: domain.ChangeDeploy, At: at, Detail: d1},
		{Kind: domain.ChangeProcessRestart, At: at},
		{Kind: domain.ChangeProcessRestart, At: at},
	}})
	if n := count(t, s, "changes"); n != 6 {
		t.Fatalf("changes rows = %d, want 6", n)
	}
}
