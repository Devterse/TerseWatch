package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeModels is an httptest GET /v1/models/{id} endpoint.
func fakeModels(t *testing.T, status int) (*httptest.Server, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"not_found_error","message":"model: nope"}}`))
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
		_, _ = w.Write([]byte(`{"type":"model","id":"` + id + `","display_name":"x","created_at":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

func TestProbe(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		key        string
		wantErr    bool
		wantStatus int // AuthFailure status, 0 = not an auth failure
	}{
		{"ok", http.StatusOK, testKey, false, 0},
		{"bad key", http.StatusOK, "sk-ant-wrong", true, http.StatusUnauthorized},
		{"forbidden", http.StatusForbidden, testKey, true, http.StatusForbidden},
		{"unknown model", http.StatusNotFound, testKey, true, http.StatusNotFound},
		{"server error", http.StatusInternalServerError, testKey, true, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, paths := fakeModels(t, c.status)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := Probe(ctx, testCfg(), c.key, WithBaseURL(srv.URL), WithHTTPClient(srv.Client()), WithMaxRetries(0))
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if len(*paths) == 0 || (*paths)[0] != "GET /v1/models/claude-sonnet-5-5" {
				t.Fatalf("requests = %v, want GET /v1/models/claude-sonnet-5-5", *paths)
			}
			if err == nil {
				return
			}
			if strings.Contains(err.Error(), c.key) {
				t.Fatalf("key leaked in error: %v", err)
			}
			status, hint, ok := AuthFailure(err)
			if status != c.wantStatus || ok != (c.wantStatus != 0) || (ok && hint == "") {
				t.Fatalf("AuthFailure = %d %q %v, want status %d", status, hint, ok, c.wantStatus)
			}
		})
	}
	if err := Probe(context.Background(), testCfg(), " "); err == nil {
		t.Fatal("probe without key must fail without a request")
	}
}

func TestAuthFailureNonAPIError(t *testing.T) {
	if _, _, ok := AuthFailure(errors.New("dial tcp: refused")); ok {
		t.Fatal("plain error classified as auth failure")
	}
	if _, _, ok := AuthFailure(nil); ok {
		t.Fatal("nil classified as auth failure")
	}
}

func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func findLog(lines []map[string]any, msg string) map[string]any {
	for _, l := range lines {
		if l["msg"] == msg {
			return l
		}
	}
	return nil
}

// Runtime 401/403/404 fail every analysis: they log at Error, transient
// failures stay at Warn.
func TestAnalyzeFailureLogLevel(t *testing.T) {
	cases := []struct {
		status int
		key    string
		level  string
	}{
		{http.StatusUnauthorized, "sk-ant-wrong-key-0000000000", "ERROR"},
		{http.StatusNotFound, testKey, "ERROR"},
		{http.StatusForbidden, testKey, "ERROR"},
		{http.StatusInternalServerError, testKey, "WARN"},
		{http.StatusTooManyRequests, testKey, "WARN"},
	}
	for _, c := range cases {
		f := newFake(t)
		f.status = c.status
		var buf bytes.Buffer
		a, err := NewAnalyzer(testCfg(), c.key, WithBaseURL(f.srv.URL), WithHTTPClient(f.srv.Client()),
			WithMaxRetries(0), WithLogger(slog.New(slog.NewJSONHandler(&buf, nil))))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Analyze(context.Background(), sampleContext()); err == nil {
			t.Fatalf("status %d: want error", c.status)
		}
		l := findLog(logLines(t, &buf), "AI analysis failed")
		if l == nil || l["level"] != c.level {
			t.Fatalf("status %d: log %v, want level %s", c.status, l, c.level)
		}
		if c.level == "ERROR" && (l["hint"] == nil || l["status"] != float64(c.status)) {
			t.Fatalf("status %d: error log without hint/status: %v", c.status, l)
		}
		if strings.Contains(buf.String(), c.key) {
			t.Fatalf("key leaked in log: %s", buf.String())
		}
	}
}

// One Info line per call with model, tokens, stop_reason and duration.
func TestAnalyzeLogsUsageAtInfo(t *testing.T) {
	f := newFake(t)
	f.reply = func() string { return messageJSON(toolUse(goodInput)) }
	var buf bytes.Buffer
	a := newTestAnalyzer(t, f, testCfg(), WithLogger(slog.New(slog.NewJSONHandler(&buf, nil))))
	if _, err := a.Analyze(context.Background(), sampleContext()); err != nil {
		t.Fatal(err)
	}
	l := findLog(logLines(t, &buf), "AI call")
	if l == nil {
		t.Fatalf("no AI call log line: %s", buf.String())
	}
	if l["level"] != "INFO" || l["model"] != "claude-sonnet-5-5" || l["input_tokens"] != float64(10) ||
		l["output_tokens"] != float64(20) || l["stop_reason"] != "tool_use" || l["duration"] == nil {
		t.Fatalf("AI call log = %v", l)
	}
}
