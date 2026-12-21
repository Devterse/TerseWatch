package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckConfig(t *testing.T) {
	// Since preflight, a config needs a chat id and its env vars set.
	p := writeConfig(t, "telegram: {chat_ids: [1]}\ntargets:\n  - {name: h, type: host}\n")
	env := func(k string) string {
		if k == "TERSEWATCH_TELEGRAM_TOKEN" {
			return "1:tok"
		}
		return ""
	}
	var out, errb bytes.Buffer
	if err := runCLI(context.Background(), []string{"check-config", "-config", p}, env, &out, &errb); err != nil {
		t.Fatalf("check-config: %v (%s)", err, errb.String())
	}
	if !strings.Contains(out.String(), "1 targets") {
		t.Fatalf("output: %q", out.String())
	}
	if err := runCLI(context.Background(), []string{"bogus"}, os.Getenv, &out, &errb); err == nil {
		t.Fatal("unknown command should fail")
	}
}

func TestDeployMark(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "markers.jsonl")
	p := writeConfig(t, fmt.Sprintf("change:\n  deploy_marker_file: %s\ntargets:\n  - {name: terselog, type: host}\n", marker))
	var out, errb bytes.Buffer
	args := []string{"deploy-mark", "-config", p, "-target", "terselog", "-version", "v1.4.2", "-commit", "abc123"}
	if err := runCLI(context.Background(), args, os.Getenv, &out, &errb); err != nil {
		t.Fatalf("deploy-mark: %v (%s)", err, errb.String())
	}
	f, err := os.Open(marker)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		t.Fatal("no marker line")
	}
	var m map[string]any
	if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
		t.Fatalf("marker line is not JSON: %v", err)
	}
	if m["target"] != "terselog" || m["version"] != "v1.4.2" || m["commit"] != "abc123" || m["ts"] == nil {
		t.Fatalf("marker: %v", m)
	}
	// unknown target is refused
	bad := []string{"deploy-mark", "-config", p, "-target", "nope", "-version", "v1"}
	if err := runCLI(context.Background(), bad, os.Getenv, &out, &errb); err == nil {
		t.Fatal("unknown target should fail")
	}
}

func TestStatusTracker(t *testing.T) {
	s := newStatusTracker([]config.Target{{Name: "db", Type: config.TypeMySQL}, {Name: "app", Type: config.TypeHTTP}})
	now := time.Now()
	up := false
	s.observe(domain.CollectResult{Target: "db", At: now, Up: &up})
	s.observe(domain.CollectResult{Target: "containers", At: now, Metrics: []domain.Metric{
		{Target: "app", Name: "http.latency_ms", Value: 12, At: now},
		{Target: "app", Name: "not.headline", Value: 1, At: now},
		{Target: "unknown", Name: "cpu.percent", Value: 1, At: now},
	}})
	got := s.snapshot()
	if len(got) != 2 || got[0].Name != "db" || got[0].Up == nil || *got[0].Up {
		t.Fatalf("db status: %+v", got)
	}
	if !got[0].LastSeen.IsZero() {
		t.Errorf("down target must not update LastSeen")
	}
	if len(got[1].Metrics) != 1 || got[1].Metrics[0].Name != "http.latency_ms" {
		t.Fatalf("app metrics: %+v", got[1].Metrics)
	}
}

// TestDaemonSmoke boots the full daemon with a host + log target and a fake
// Telegram server, without an AI key, and checks it shuts down cleanly and
// never logs the bot token.
func TestDaemonSmoke(t *testing.T) {
	const token = "123456:SECRET-TOKEN-VALUE"
	tg := testutil.NewTelegramServer(t, token, testutil.WithHandler(func(c testutil.TelegramCall) (int, string) {
		if c.Method == "getUpdates" {
			time.Sleep(50 * time.Millisecond) // emulate a short long-poll
		}
		return 0, "" // default response
	}))

	dir := t.TempDir()
	logFile := filepath.Join(dir, "app.log")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf(`
data_dir: %s
intervals: {liveness: 1s, metrics: 1s, stream: 1s, timeout: 1s}
telegram:
  token_env: TW_TEST_TOKEN
  chat_ids: [1]
  api_base: %s
change:
  deploy_marker_file: %s
targets:
  - {name: h, type: host}
  - name: app-log
    type: log
    log: {path: %s}
rules:
  - {name: errors, target: app-log, metric: log.errors, op: ">", value: 0, for: 0s}
`, dir, tg.URL, filepath.Join(dir, "markers.jsonl"), logFile)
	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"TW_TEST_TOKEN": token}
	var logs syncBuffer
	logger := newLogger(&logs, "debug")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runDaemon(ctx, cfg, func(k string) string { return env[k] }, logger) }()

	time.Sleep(1500 * time.Millisecond)
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(f, "2026-12-19 10:00:00 ERROR something broke id=42")
	f.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runDaemon: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("daemon did not shut down")
	}
	if strings.Contains(logs.String(), "SECRET-TOKEN-VALUE") {
		t.Fatal("bot token leaked into logs")
	}
	if n := len(tg.CallsTo("sendMessage")) + len(tg.CallsTo("editMessageText")); n == 0 {
		t.Fatalf("expected the log error rule to send an alert; logs:\n%s", logs.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "tersewatch.db")); err != nil {
		t.Fatalf("db not created: %v", err)
	}
}

func TestDaemonRequiresToken(t *testing.T) {
	cfg, err := config.Parse([]byte("data_dir: " + t.TempDir() + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	err = runDaemon(context.Background(), cfg, func(string) string { return "" }, newLogger(&bytes.Buffer{}, "error"))
	if err == nil || !strings.Contains(err.Error(), "TERSEWATCH_TELEGRAM_TOKEN") {
		t.Fatalf("want missing token error, got %v", err)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestDaemonBadMaskPatternErrorReadsOnce(t *testing.T) {
	cfg, err := config.Parse([]byte("data_dir: " + t.TempDir() + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AI.ExtraMaskPatterns = []string{"("}
	env := map[string]string{cfg.Telegram.TokenEnv: "123:tok", cfg.AI.APIKeyEnv: "sk-test"}
	err = runDaemon(context.Background(), cfg, func(k string) string { return env[k] }, newLogger(&bytes.Buffer{}, "error"))
	if err == nil {
		t.Fatal("want invalid mask pattern error")
	}
	if got := err.Error(); !strings.HasPrefix(got, "ai: extra mask pattern #1: ") || strings.Contains(got, "ai: ai:") {
		t.Fatalf("err = %q", got)
	}
}
