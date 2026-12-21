// Command tersewatch is the TerseWatch daemon and its small CLI helpers.
//
//	tersewatch [run] -config config.yaml      run the daemon
//	tersewatch check-config -config config.yaml
//	tersewatch check -config config.yaml [-send-test]
//	tersewatch deploy-mark -config config.yaml -target terselog -version v1.4.2 -commit abc123
//	tersewatch -version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Devterse/TerseWatch/internal/collector/change"
	"github.com/Devterse/TerseWatch/internal/config"
)

// version is stamped at build time: go build -ldflags "-X main.version=v1.2.3".
var version = "dev"

const usage = "usage: tersewatch [run|check-config|check|deploy-mark|version] -config config.yaml [flags]"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runCLI(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "tersewatch:", err)
		os.Exit(1)
	}
}

func runCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	cmd := "run"
	if len(args) > 0 {
		switch a := args[0]; {
		case a == "-h" || a == "-help" || a == "--help":
			cmd, args = "help", args[1:]
		case a == "-version" || a == "--version":
			cmd, args = "version", args[1:]
		case a != "" && a[0] != '-':
			cmd, args = a, args[1:]
		}
	}
	err := dispatch(ctx, cmd, args, getenv, stdout, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil // "<cmd> -h" printed its usage: not a failure
	}
	return err
}

func dispatch(ctx context.Context, cmd string, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	switch cmd {
	case "run":
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cfgPath := fs.String("config", "config.yaml", "config file")
		logLevel := fs.String("log-level", "info", "debug|info|warn|error")
		if err := fs.Parse(args); err != nil {
			return err
		}
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		// Every unusable-config problem at once, before anything starts.
		if err := cfg.Preflight(getenv); err != nil {
			return fmt.Errorf("config %s is not ready to run:\n%w", *cfgPath, err)
		}
		logger := newLogger(stderr, *logLevel)
		if w := heartbeatWarning(cfg, getenv); w != "" {
			logger.Warn(w)
		}
		return runDaemon(ctx, cfg, getenv, logger)
	case "check-config":
		fs := flag.NewFlagSet("check-config", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cfgPath := fs.String("config", "config.yaml", "config file")
		if err := fs.Parse(args); err != nil {
			return err
		}
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		if w := heartbeatWarning(cfg, getenv); w != "" {
			fmt.Fprintln(stdout, "WARN", w)
		}
		if err := cfg.Preflight(getenv); err != nil {
			lines := errorLines(err)
			for _, l := range lines {
				fmt.Fprintln(stdout, "FAIL", l)
			}
			return fmt.Errorf("config %s: %d problem(s) found", *cfgPath, len(lines))
		}
		fmt.Fprintf(stdout, "config OK: %d targets, %d rules\n", len(cfg.Targets), len(cfg.Rules))
		return nil
	case "check":
		return checkCommand(ctx, args, getenv, stdout, stderr)
	case "deploy-mark":
		return deployMark(args, stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, "tersewatch", version)
		return nil
	case "help":
		fmt.Fprintln(stdout, usage)
		return nil
	default:
		return fmt.Errorf("unknown command %q (run, check-config, check, deploy-mark, version)", cmd)
	}
}

// deployMark appends one JSON line to the configured deploy marker file. It
// opens no network ports; the daemon's change collector tails the file.
func deployMark(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("deploy-mark", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "config.yaml", "config file")
	file := fs.String("file", "", "deploy marker file (overrides config change.deploy_marker_file)")
	target := fs.String("target", "", "target name (required)")
	version := fs.String("version", "", "deployed version")
	commit := fs.String("commit", "", "deployed commit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := *file
	if path == "" {
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		if _, ok := cfg.TargetByName(*target); !ok {
			return fmt.Errorf("deploy-mark: unknown target %q", *target)
		}
		path = cfg.Change.DeployMarkerFile
	}
	if path == "" {
		return errors.New("deploy-mark: no marker file (set change.deploy_marker_file or -file)")
	}
	m := change.DeployMark{TS: time.Now().UTC(), Target: *target, Version: *version, Commit: *commit}
	if err := m.Validate(); err != nil {
		return fmt.Errorf("deploy-mark: %w", err)
	}
	if err := change.AppendDeployMark(path, m); err != nil {
		return fmt.Errorf("deploy-mark: %w", err)
	}
	fmt.Fprintf(stdout, "deploy marked: %s %s %s\n", m.Target, m.Version, m.Commit)
	return nil
}

func newLogger(w io.Writer, level string) *slog.Logger {
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(level)); err != nil {
		lv = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lv}))
}
