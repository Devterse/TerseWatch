package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func noEnv(string) string { return "" }

func TestRunCLIHelp(t *testing.T) {
	var out, errb bytes.Buffer
	if err := runCLI(context.Background(), []string{"help"}, noEnv, &out, &errb); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(out.String(), "usage: tersewatch") {
		t.Errorf("help: output %q", out.String())
	}

	for _, arg := range []string{"-h", "-help", "--help"} {
		out.Reset()
		errb.Reset()
		if err := runCLI(context.Background(), []string{arg}, noEnv, &out, &errb); err != nil {
			t.Errorf("%s: err = %v, want nil", arg, err)
		}
		if !strings.Contains(out.String(), "usage: tersewatch") {
			t.Errorf("%s: stdout %q, want top-level usage", arg, out.String())
		}
	}
	// "<cmd> -h" prints that command's flags and is not an error.
	for _, cmd := range []string{"run", "check-config", "check", "deploy-mark"} {
		errb.Reset()
		if err := runCLI(context.Background(), []string{cmd, "-h"}, noEnv, &out, &errb); err != nil {
			t.Errorf("%s -h: err = %v, want nil", cmd, err)
		}
		if !strings.Contains(errb.String(), "-config") {
			t.Errorf("%s -h: stderr %q, want flag usage", cmd, errb.String())
		}
	}
}

func TestRunCLIErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.yaml")
	invalid := writeConfig(t, "targets:\n  - {name: h, type: host}\n  - {name: h, type: host}\n")
	valid := writeConfig(t, "data_dir: "+dir+"\ntargets:\n  - {name: h, type: host}\n")

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"unknown command", []string{"bogus"}, `unknown command "bogus"`},
		{"run bad flag", []string{"run", "-nope"}, "flag provided but not defined"},
		{"implicit run bad flag", []string{"-nope"}, "flag provided but not defined"},
		{"run missing config", []string{"run", "-config", missing}, "nope.yaml"},
		{"run invalid config", []string{"-config", invalid}, "duplicate name"},
		{"run without token", []string{"run", "-config", valid, "-log-level", "error"}, "TERSEWATCH_TELEGRAM_TOKEN"},
		{"check-config bad flag", []string{"check-config", "-x"}, "flag provided but not defined"},
		{"check-config missing", []string{"check-config", "-config", missing}, "nope.yaml"},
		{"check-config invalid", []string{"check-config", "-config", invalid}, "duplicate name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			err := runCLI(context.Background(), c.args, noEnv, &out, &errb)
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, c.wantErr)
			}
			if out.Len() != 0 {
				t.Errorf("stdout on error: %q", out.String())
			}
		})
	}
}

func TestDeployMarkVariants(t *testing.T) {
	dir := t.TempDir()
	missingCfg := filepath.Join(dir, "missing.yaml")
	noMarkerCfg := writeConfig(t, "targets:\n  - {name: app, type: host}\n")

	t.Run("file override skips config", func(t *testing.T) {
		marker := filepath.Join(dir, "override.jsonl")
		var out, errb bytes.Buffer
		args := []string{"deploy-mark", "-config", missingCfg, "-file", marker, "-target", "app", "-version", "v2", "-commit", "c0ffee"}
		if err := runCLI(context.Background(), args, noEnv, &out, &errb); err != nil {
			t.Fatalf("deploy-mark -file: %v (%s)", err, errb.String())
		}
		b, err := os.ReadFile(marker)
		if err != nil || !strings.Contains(string(b), `"version":"v2"`) || strings.Count(string(b), "\n") != 1 {
			t.Fatalf("marker = %q, %v", b, err)
		}
		if !strings.Contains(out.String(), "deploy marked: app v2 c0ffee") {
			t.Errorf("stdout = %q", out.String())
		}
		// appends, never truncates
		if err := runCLI(context.Background(), args, noEnv, &out, &errb); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(marker); strings.Count(string(b), "\n") != 2 {
			t.Errorf("second mark did not append: %q", b)
		}
	})

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no marker file configured", []string{"-config", noMarkerCfg, "-target", "app", "-version", "v1"}, "no marker file"},
		{"missing config without -file", []string{"-config", missingCfg, "-target", "app"}, "missing.yaml"},
		{"bad flag", []string{"-bogus"}, "flag provided but not defined"},
		{"validation: no target", []string{"-file", filepath.Join(dir, "m.jsonl"), "-version", "v1"}, "deploy-mark:"},
		{"append fails", []string{"-file", dir, "-target", "app", "-version", "v1"}, "deploy-mark:"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			err := runCLI(context.Background(), append([]string{"deploy-mark"}, c.args...), noEnv, &out, &errb)
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, c.wantErr)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, "m.jsonl")); !os.IsNotExist(err) {
		t.Errorf("invalid mark must not create the marker file: %v", err)
	}
}

func TestNewLoggerLevels(t *testing.T) {
	cases := []struct {
		level string
		want  slog.Level // lowest enabled level
	}{
		{"debug", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"error", slog.LevelError},
		{"DEBUG", slog.LevelDebug},
		{"bogus", slog.LevelInfo},
		{"", slog.LevelInfo},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		l := newLogger(&buf, c.level)
		ctx := context.Background()
		if !l.Enabled(ctx, c.want) {
			t.Errorf("%q: level %v disabled", c.level, c.want)
		}
		if c.want > slog.LevelDebug && l.Enabled(ctx, c.want-1) {
			t.Errorf("%q: level below %v enabled", c.level, c.want)
		}
		l.Log(ctx, c.want, "hello")
		if !strings.HasPrefix(buf.String(), "{") || !strings.Contains(buf.String(), `"msg":"hello"`) {
			t.Errorf("%q: not JSON output: %q", c.level, buf.String())
		}
	}
}
