package change

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestNewEmptyAndNames(t *testing.T) {
	ts, err := New(config.ChangeConfig{}, config.Intervals{})
	if err != nil || ts.Target != TargetName || len(ts.Collectors) != 0 {
		t.Fatalf("empty config: %+v %v", ts, err)
	}
	dir := t.TempDir()
	ts, err = New(config.ChangeConfig{
		DeployMarkerFile: filepath.Join(dir, "deploys.jsonl"),
		WatchFiles:       []config.WatchedFile{{Target: "terselog", Path: filepath.Join(dir, "app.yml")}},
	}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	if len(ts.Collectors) != 2 {
		t.Fatalf("collectors %d", len(ts.Collectors))
	}
	if ts.Collectors[0].Interval != 15*time.Second || ts.Collectors[1].Interval != 2*time.Second {
		t.Fatal("intervals")
	}
	if ts.Collectors[0].Collector.Name() == ts.Collectors[1].Collector.Name() {
		t.Fatal("collector names must be unique")
	}
	if _, err := New(config.ChangeConfig{WatchFiles: []config.WatchedFile{{Path: "x"}}}, config.Intervals{}); err == nil {
		t.Fatal("watch file without target should fail")
	}
}

func TestWatcher(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "app.yml")
	if err := os.WriteFile(cfgPath, []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "later.conf")
	w, err := newWatcher([]config.WatchedFile{{Target: "terselog", Path: cfgPath}, {Target: "main-db", Path: missing}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	res, err := w.Collect(ctx)
	if err == nil {
		t.Fatal("missing file should be reported once")
	}
	if len(res.Changes) != 0 {
		t.Fatal("first observation is a baseline")
	}
	if _, err := w.Collect(ctx); err != nil {
		t.Fatalf("missing file should only be reported on transition, got %v", err)
	}

	// Modify file: new mtime and size.
	if err := os.WriteFile(cfgPath, []byte("a: 2\nb: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(cfgPath, future, future); err != nil {
		t.Fatal(err)
	}
	res, err = w.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 1 {
		t.Fatalf("want 1 change, got %+v", res.Changes)
	}
	ch := res.Changes[0]
	if ch.Kind != domain.ChangeConfigChange || ch.Target != "terselog" || ch.Detail["path"] != cfgPath ||
		ch.Detail["old_size"] != "5" || ch.Detail["new_size"] != "10" || ch.Detail["old_mtime"] == ch.Detail["new_mtime"] {
		t.Fatalf("bad change %+v", ch)
	}
	if res.Target != TargetName {
		t.Fatalf("result target %q", res.Target)
	}
	for _, v := range ch.Detail {
		if strings.Contains(v, "a: 2") {
			t.Fatal("file contents must never appear")
		}
	}

	// Unchanged => nothing. Missing file appears => baseline only.
	if err := os.WriteFile(missing, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = w.Collect(ctx)
	if err != nil || len(res.Changes) != 0 {
		t.Fatalf("got %+v %v", res.Changes, err)
	}
}

func TestWatcherNeverOpensFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read anything")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "secret.env")
	if err := os.WriteFile(p, []byte("PASSWORD=x"), 0o000); err != nil {
		t.Fatal(err)
	}
	w, _ := newWatcher([]config.WatchedFile{{Target: "t", Path: p}})
	if _, err := w.Collect(context.Background()); err != nil {
		t.Fatalf("stat-only watcher must work on unreadable files: %v", err)
	}
}

func TestAppendDeployMarkAndTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deploys.jsonl")
	m := newMarkerTail(path, DefaultReplayLookback)
	defer m.Close()
	clock := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return clock }

	// File does not exist yet: no error, no events.
	res, err := m.Collect(context.Background())
	if err != nil || len(res.Changes) != 0 {
		t.Fatalf("missing marker file: %v %+v", err, res)
	}

	ts := clock.Add(-time.Minute)
	if err := AppendDeployMark(path, DeployMark{TS: ts, Target: "terselog", Version: "v1.4.2", Commit: "abc123"}); err != nil {
		t.Fatal(err)
	}
	if err := AppendDeployMark(path, DeployMark{Target: "api", Version: "v2"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o640 {
		t.Fatalf("perm %v", fi.Mode().Perm())
	}
	// Garbage, over-long and invalid lines are skipped.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	_, _ = f.WriteString("not json\n{\"target\":\"\",\"version\":\"x\"}\n{\"target\":\"x\",\"version\":\"" + strings.Repeat("v", 5000) + "\"}\n")
	_ = f.Close()

	res, err = m.Collect(context.Background())
	if err == nil {
		t.Fatal("skipped lines should be reported")
	}
	if len(res.Changes) != 2 {
		t.Fatalf("want 2 deploy events, got %+v", res.Changes)
	}
	d := res.Changes[0]
	if d.Kind != domain.ChangeDeploy || d.Target != "terselog" || d.Detail["version"] != "v1.4.2" || d.Detail["commit"] != "abc123" || !d.At.Equal(ts) {
		t.Fatalf("bad event %+v", d)
	}
	if res.Changes[1].Target != "api" || res.Changes[1].Detail["commit"] != "" {
		t.Fatalf("bad event %+v", res.Changes[1])
	}
	if _, ok := res.Changes[1].Detail["commit"]; ok {
		t.Fatal("empty commit should be omitted")
	}

	// With replay disabled, a restarted tail does not replay history.
	m2 := newMarkerTail(path, 0)
	defer m2.Close()
	res, err = m2.Collect(context.Background())
	if err != nil || len(res.Changes) != 0 {
		t.Fatalf("history replayed: %+v %v", res.Changes, err)
	}
}

func TestAppendDeployMarkValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.jsonl")
	bad := []DeployMark{
		{Version: "v1"},
		{Target: "t"},
		{Target: strings.Repeat("t", MaxTargetLen+1), Version: "v"},
		{Target: "t", Commit: strings.Repeat("c", MaxCommitLen+1)},
	}
	for i, m := range bad {
		if err := AppendDeployMark(path, m); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
	if err := AppendDeployMark("", DeployMark{Target: "t", Version: "v"}); err == nil {
		t.Error("empty path should fail")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("invalid marks must not create/write the file")
	}
	// Newlines in fields cannot break the one-line format.
	if err := AppendDeployMark(path, DeployMark{Target: "t", Version: "v1\n{\"target\":\"evil\"}"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if strings.Count(string(b), "\n") != 1 {
		t.Fatalf("mark must be exactly one line: %q", b)
	}
	var back DeployMark
	if err := json.Unmarshal(b, &back); err != nil || back.Target != "t" || back.TS.IsZero() {
		t.Fatalf("round trip: %+v %v", back, err)
	}
}

func TestParseMarkFutureTimestamp(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	ev, tsOK, ok := parseMark([]byte(`{"ts":"2030-01-01T00:00:00Z","target":"t","version":"v"}`), now)
	if !ok || tsOK || !ev.At.Equal(now) {
		t.Fatalf("future ts should be clamped to now: %+v", ev)
	}
	ev, tsOK, ok = parseMark([]byte(`{"ts":"garbage","target":"t","commit":"c"}`), now)
	if !ok || tsOK || !ev.At.Equal(now) {
		t.Fatalf("bad ts falls back to now: %+v", ev)
	}
}

func writeMarks(t *testing.T, path string, marks ...DeployMark) {
	t.Helper()
	for _, mk := range marks {
		if err := AppendDeployMark(path, mk); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMarkerReplayOnStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deploys.jsonl")
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	writeMarks(t, path,
		DeployMark{TS: now.Add(-7 * time.Hour), Target: "old", Version: "v0"},
		DeployMark{TS: now.Add(-2 * time.Hour), Target: "terselog", Version: "v1.4.2"},
	)
	// A mark without ts cannot be dated: never replayed.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	_, _ = f.WriteString(`{"target":"nots","version":"v"}` + "\n")
	_ = f.Close()

	m := newMarkerTail(path, 6*time.Hour)
	defer m.Close()
	m.now = func() time.Time { return now }
	res, err := m.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 1 || res.Changes[0].Target != "terselog" || !res.Changes[0].At.Equal(now.Add(-2*time.Hour)) {
		t.Fatalf("want only the in-window mark replayed, got %+v", res.Changes)
	}
	// Subsequent polls: only new marks, no re-replay.
	res, _ = m.Collect(context.Background())
	if len(res.Changes) != 0 {
		t.Fatalf("replayed twice: %+v", res.Changes)
	}
	writeMarks(t, path, DeployMark{TS: now, Target: "api", Version: "v2"})
	res, _ = m.Collect(context.Background())
	if len(res.Changes) != 1 || res.Changes[0].Target != "api" {
		t.Fatalf("new mark: %+v", res.Changes)
	}
}

func TestMarkerReplayCapped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deploys.jsonl")
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var marks []DeployMark
	for i := range maxMarksPerPoll + 30 {
		marks = append(marks, DeployMark{TS: now.Add(-time.Hour + time.Duration(i)*time.Second), Target: "t", Version: fmt.Sprintf("v%d", i)})
	}
	writeMarks(t, path, marks...)
	m := newMarkerTail(path, 6*time.Hour)
	defer m.Close()
	m.now = func() time.Time { return now }
	res, err := m.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != maxMarksPerPoll {
		t.Fatalf("replay must be capped at %d, got %d", maxMarksPerPoll, len(res.Changes))
	}
	if got := res.Changes[len(res.Changes)-1].Detail["version"]; got != fmt.Sprintf("v%d", maxMarksPerPoll+29) {
		t.Fatalf("newest marks must be kept, last = %s", got)
	}
	res, _ = m.Collect(context.Background())
	if len(res.Changes) != 0 {
		t.Fatal("replay must not continue on later polls")
	}
}

func TestMarkerCapDoesNotDropMarks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deploys.jsonl")
	m := newMarkerTail(path, 0)
	defer m.Close()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	_, _ = m.Collect(context.Background()) // missing file
	total := maxMarksPerPoll*2 + 17
	var marks []DeployMark
	for i := range total {
		marks = append(marks, DeployMark{TS: now, Target: "t", Version: fmt.Sprintf("v%d", i)})
	}
	writeMarks(t, path, marks...)
	var got []string
	for range 5 {
		res, err := m.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Changes) > maxMarksPerPoll {
			t.Fatalf("poll returned %d > cap", len(res.Changes))
		}
		for _, c := range res.Changes {
			got = append(got, c.Detail["version"])
		}
	}
	if len(got) != total {
		t.Fatalf("got %d marks, want %d (none dropped)", len(got), total)
	}
	for i, v := range got {
		if v != fmt.Sprintf("v%d", i) {
			t.Fatalf("order broken at %d: %s", i, v)
		}
	}
}
