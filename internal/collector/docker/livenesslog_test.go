package docker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
)

type pingErrEngine struct {
	fakeEngine
	mu  sync.Mutex
	err error
}

func (p *pingErrEngine) Ping(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *pingErrEngine) set(err error) {
	p.mu.Lock()
	p.err = err
	p.mu.Unlock()
}

// Regression (A1 R10): see the mysql test of the same name.
func TestLivenessFailureReasonLogged(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	eng := &pingErrEngine{}
	lc := newTargetSet(target("tcp://unused:1"), eng, config.Intervals{}, options{log: log, now: time.Now}).Collectors[0].Collector

	eng.set(errors.New("docker GET /_ping: status 403 Forbidden"))
	for range 3 {
		_, _ = lc.Collect(context.Background())
	}
	eng.set(errors.New("dial tcp 127.0.0.1:2375: connect: connection refused"))
	_, _ = lc.Collect(context.Background())
	eng.set(nil)
	_, _ = lc.Collect(context.Background())
	_, _ = lc.Collect(context.Background())

	out := buf.String()
	if n := strings.Count(out, `level=WARN msg="docker liveness ping failed"`); n != 2 {
		t.Fatalf("want 2 Warn, got %d:\n%s", n, out)
	}
	if n := strings.Count(out, `level=INFO msg="docker liveness recovered"`); n != 1 {
		t.Fatalf("want one Info on recovery, got %d:\n%s", n, out)
	}
}
