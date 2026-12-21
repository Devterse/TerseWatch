package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Devterse/TerseWatch/internal/ai"
)

func probeLog(t *testing.T, status int, key string) map[string]any {
	t.Helper()
	srv := fakeAnthropicModels(t, status)
	logs := &syncBuffer{}
	probeAI(context.Background(), parseConfig(t, "targets:\n  - {name: h, type: host}\n").AI, key,
		newLogger(logs, "debug"), ai.WithBaseURL(srv.URL), ai.WithMaxRetries(0))
	if strings.Contains(logs.String(), key) {
		t.Fatalf("key in logs: %s", logs.String())
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one log line, got %q", logs.String())
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestProbeAILogLevels(t *testing.T) {
	if l := probeLog(t, http.StatusOK, checkKey); l["level"] != "INFO" || l["msg"] != "AI key and model check OK" {
		t.Errorf("ok: %v", l)
	}
	l := probeLog(t, http.StatusOK, "sk-ant-wrong-key-123456")
	if l["level"] != "ERROR" || l["status"] != float64(401) || !strings.Contains(l["hint"].(string), "ai.api_key_env") {
		t.Errorf("bad key: %v", l)
	}
	l = probeLog(t, http.StatusNotFound, checkKey)
	if l["level"] != "ERROR" || l["status"] != float64(404) || !strings.Contains(l["hint"].(string), "ai.model") {
		t.Errorf("unknown model: %v", l)
	}
	if l := probeLog(t, http.StatusInternalServerError, checkKey); l["level"] != "WARN" {
		t.Errorf("server error: %v", l)
	}
}

// The daemon probes only when a key is set; the probe itself runs in run(),
// never in buildComponents, so a slow API cannot delay startup.
func TestBuildComponentsAIProbeWiring(t *testing.T) {
	cfg := parseConfig(t, "data_dir: "+filepath.Join(t.TempDir(), "d")+"\ntelegram: {chat_ids: [1]}\ntargets:\n  - {name: h, type: host}\n")
	for _, key := range []string{"", "sk-ant-x"} {
		env := map[string]string{cfg.Telegram.TokenEnv: "1:tok", cfg.AI.APIKeyEnv: key}
		c, err := buildComponents(context.Background(), cfg, func(k string) string { return env[k] }, newLogger(&syncBuffer{}, "error"))
		if err != nil {
			t.Fatal(err)
		}
		if (c.aiProbe != nil) != (key != "") {
			t.Errorf("key %q: aiProbe set = %v", key, c.aiProbe != nil)
		}
		c.shutdown()
	}
}
