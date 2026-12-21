package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// A config that parses but cannot alert: no chat ids, unset token, unset
// MySQL DSN and unset Redis password. Before preflight check-config said
// "config OK" and run started; now every problem is listed at once.
const unreadyConfig = `
data_dir: %DIR%
heartbeat: {url_env: TW_HB_URL}
targets:
  - {name: h, type: host}
  - name: db
    type: mysql
    mysql: {dsn_env: TW_DB_DSN}
  - name: cache
    type: redis
    redis: {addr: "127.0.0.1:6379", password_env: TW_REDIS_PW}
`

func unready(t *testing.T) string {
	t.Helper()
	return writeConfig(t, strings.ReplaceAll(unreadyConfig, "%DIR%", t.TempDir()))
}

func TestCheckConfigListsAllPreflightProblems(t *testing.T) {
	var out, errb bytes.Buffer
	err := runCLI(context.Background(), []string{"check-config", "-config", unready(t)}, noEnv, &out, &errb)
	if err == nil || !strings.Contains(err.Error(), "4 problem(s)") {
		t.Fatalf("err = %v, want 4 problems", err)
	}
	got := out.String()
	for _, want := range []string{"FAIL telegram.chat_ids", "TERSEWATCH_TELEGRAM_TOKEN", "TW_DB_DSN", "TW_REDIS_PW",
		"WARN heartbeat: heartbeat.url_env names TW_HB_URL but it is not set"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "config OK") {
		t.Errorf("unready config reported OK:\n%s", got)
	}
}

func TestRunRefusesUnreadyConfig(t *testing.T) {
	var out, errb bytes.Buffer
	err := runCLI(context.Background(), []string{"run", "-config", unready(t), "-log-level", "error"}, noEnv, &out, &errb)
	if err == nil {
		t.Fatal("run started with an unready config")
	}
	for _, want := range []string{"not ready to run", "telegram.chat_ids", "TERSEWATCH_TELEGRAM_TOKEN", "TW_DB_DSN", "TW_REDIS_PW"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err lacks %q: %v", want, err)
		}
	}
}

func TestHeartbeatWarningOnlyWhenNamedAndEmpty(t *testing.T) {
	cfg := parseConfig(t, "targets:\n  - {name: h, type: host}\n")
	if w := heartbeatWarning(cfg, noEnv); w != "" {
		t.Errorf("no url_env: warning %q", w)
	}
	cfg.Heartbeat.URLEnv = "TW_HB"
	if w := heartbeatWarning(cfg, noEnv); !strings.Contains(w, "TW_HB") {
		t.Errorf("unset url_env: warning %q", w)
	}
	if w := heartbeatWarning(cfg, func(string) string { return "https://hc.example/abc" }); w != "" {
		t.Errorf("set url_env: warning %q", w)
	}
}

func TestVersion(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"-version"}, {"--version"}} {
		var out, errb bytes.Buffer
		if err := runCLI(context.Background(), args, noEnv, &out, &errb); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if got := out.String(); got != "tersewatch "+version+"\n" {
			t.Errorf("%v: output %q", args, got)
		}
	}
	if version != "dev" {
		t.Errorf("unstamped test binary version = %q, want dev", version)
	}
}
