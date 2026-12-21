package mysql

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
)

// Regression (A1 R10): the liveness failure reason (auth, connection
// refused) is logged at Warn on the first failure and on a reason change,
// not only at Debug, and recovery is logged at Info.
func TestLivenessFailureReasonLogged(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	src := &fakeSource{answer: func(string) ([][]string, error) { return nil, nil }}
	ts := newTargetSet("main-db", src, src, config.Intervals{Timeout: config.Duration(2 * time.Second)}, log, time.Now)
	lc := ts.Collectors[0].Collector

	setErr := func(err error) {
		src.mu.Lock()
		src.pingErr = err
		src.mu.Unlock()
	}
	setErr(errors.New("ping: Error 1045 (28000): Access denied for user 'tw'@'10.0.0.9' (using password: YES)"))
	for range 3 {
		if r, err := lc.Collect(context.Background()); err != nil || r.Up == nil || *r.Up {
			t.Fatalf("want down, got %+v %v", r.Up, err)
		}
	}
	setErr(errors.New("ping: dial tcp 10.0.0.5:3306: connect: connection refused"))
	_, _ = lc.Collect(context.Background())
	setErr(nil)
	_, _ = lc.Collect(context.Background())
	_, _ = lc.Collect(context.Background())

	out := buf.String()
	if n := strings.Count(out, `level=WARN msg="mysql liveness ping failed"`); n != 2 {
		t.Fatalf("want 2 Warn (first failure, reason change), got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "Access denied") || !strings.Contains(out, "connection refused") {
		t.Fatalf("reasons missing:\n%s", out)
	}
	if n := strings.Count(out, `level=INFO msg="mysql liveness recovered"`); n != 1 {
		t.Fatalf("want one Info on recovery, got %d:\n%s", n, out)
	}
}
