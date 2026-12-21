package collector

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestFailureLogWarnsOncePerReason(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var f FailureLog
	f.OK(log, "recovered") // never failed: silent
	refused := func(port string) error {
		return errors.New("dial tcp 127.0.0.1:" + port + "->10.0.0.5:6379: connect: connection refused")
	}
	f.Fail(log, "ping failed", refused("51000"))
	f.Fail(log, "ping failed", refused("51001")) // same reason, other ephemeral port
	f.Fail(log, "ping failed", refused("51002"))
	f.Fail(log, "ping failed", errors.New("NOPERM this user has no permissions to run the 'ping' command"))
	f.Fail(log, "ping failed", errors.New("NOPERM this user has no permissions to run the 'ping' command"))
	f.OK(log, "recovered")
	f.OK(log, "recovered")
	f.Fail(log, "ping failed", refused("51003"))

	out := buf.String()
	if n := strings.Count(out, "level=WARN"); n != 3 {
		t.Fatalf("want 3 Warn (first, reason change, after recovery), got %d:\n%s", n, out)
	}
	if n := strings.Count(out, "level=INFO msg=recovered"); n != 1 {
		t.Fatalf("want one Info on recovery, got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "NOPERM") || !strings.Contains(out, "connection refused") {
		t.Fatalf("reason missing:\n%s", out)
	}
}
