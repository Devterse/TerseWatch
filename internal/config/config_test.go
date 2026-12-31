package config

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseDuration(t *testing.T) {
	cases := map[string]time.Duration{"15s": 15 * time.Second, "6h": 6 * time.Hour, "7d": 7 * 24 * time.Hour, "0d": 0}
	for in, want := range cases {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "x", "-1d", "1.5d"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) want error", bad)
		}
	}
}

func TestExampleConfigLoads(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	c, err := Load(filepath.Join(filepath.Dir(file), "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("Load example: %v", err)
	}
	if c.Incident.ChangeLookback.D() != 6*time.Hour || c.Retention.Rollup5m.D() != 15*24*time.Hour {
		t.Errorf("unexpected durations: %+v %+v", c.Incident, c.Retention)
	}
	if len(c.Telegram.AllowedChatIDs) != 1 {
		t.Errorf("allowed chat ids should default to chat_ids: %v", c.Telegram.AllowedChatIDs)
	}
	if tg, ok := c.TargetByName("terselog"); !ok || len(tg.DependsOn) != 2 {
		t.Errorf("terselog target: %+v %v", tg, ok)
	}
}

func TestDefaults(t *testing.T) {
	c, err := Parse([]byte("targets:\n  - name: h\n    type: host\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Intervals.Liveness.D() != 10*time.Second || c.Intervals.Metrics.D() != 15*time.Second || c.Intervals.Heavy.D() != 5*time.Minute {
		t.Errorf("intervals: %+v", c.Intervals)
	}
	if c.Retention.Raw.D() != 48*time.Hour || c.Retention.Rollup1h.D() != 90*24*time.Hour {
		t.Errorf("retention: %+v", c.Retention)
	}
	if c.AI.APIKeyEnv != "ANTHROPIC_API_KEY" || c.AI.InputTokenBudget != 8000 {
		t.Errorf("ai: %+v", c.AI)
	}
	if got := c.Targets[0].Host.DiskPaths; len(got) != 1 || got[0] != "/" {
		t.Errorf("disk paths: %v", got)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name, yaml, want string
	}{
		{"cycle", `
targets:
  - {name: a, type: host, depends_on: [b]}
  - {name: b, type: host, depends_on: [c]}
  - {name: c, type: host, depends_on: [a]}
`, "cycle"},
		{"unknown dep", `
targets:
  - {name: a, type: host, depends_on: [zzz]}
`, "unknown target"},
		{"self dep", `
targets:
  - {name: a, type: host, depends_on: [a]}
`, "itself"},
		{"duplicate", `
targets:
  - {name: a, type: host}
  - {name: a, type: host}
`, "duplicate"},
		{"pool too big", `
targets:
  - name: db
    type: mysql
    mysql: {dsn_env: X, max_conns: 5}
`, "max_conns"},
		{"redis pool too big", `
targets:
  - name: r
    type: redis
    redis: {addr: "x:1", max_conns: 3}
`, "max_conns"},
		{"raw docker socket", `
targets:
  - name: d
    type: docker
    docker: {host: "unix:///var/run/docker.sock"}
`, "socket proxy"},
		{"bad op", `
targets:
  - {name: a, type: host}
rules:
  - {name: r, target: a, metric: m, op: "=~", value: 1}
`, "invalid op"},
		{"duplicate rule name", `
targets:
  - {name: a, type: host}
rules:
  - {name: disk, target: a, metric: m, op: ">", value: 80}
  - {name: disk, target: a, metric: m, op: ">", value: 90}
`, `duplicate rule name "disk"`},
		{"negative for", `
targets:
  - {name: a, type: host}
rules:
  - {name: r, target: a, metric: m, op: ">", value: 1, for: -5m}
`, "negative"},
		{"negative within", `
targets:
  - {name: a, type: host}
rules:
  - {name: r, target: a, metric: m, op: ">", value: 1, kind: trend, within: -1h}
`, "negative"},
		{"rule unknown target", `
rules:
  - {name: r, target: nope, metric: m, op: ">", value: 1}
`, "unknown target"},
		{"unknown field", `
targets:
  - {name: a, type: host, bogus: 1}
`, "bogus"},
		{"docker target_map unknown", `
targets:
  - name: d
    type: docker
    docker: {host: "tcp://127.0.0.1:2375", target_map: {app-ctr: nope}}
`, "target_map"},
		{"bad timezone", `
report: {enabled: true, timezone: Mars/Olympus}
`, "timezone"},
		{"bad report time", `
report: {at: "25:99"}
`, "report.at"},
		{"reserved change name", `
targets:
  - {name: change, type: host}
`, "reserved"},
		{"bad log regex", `
targets:
  - name: l
    type: log
    log: {path: /x.log, patterns: ["(unclosed"]}
`, "log.patterns"},
		{"ftp http url", `
targets:
  - name: a
    type: http
    http: {url: "ftp://x/health"}
`, "scheme"},
		{"bad actuator url", `
targets:
  - name: a
    type: http
    http: {url: "http://x/health", actuator_base: "nohost"}
`, "actuator_base"},
		{"ftp docker host", `
targets:
  - name: d
    type: docker
    docker: {host: "ftp://127.0.0.1:2375"}
`, "docker.host"},
		{"similar limit too big", `
incident: {similar_limit: 10}
`, "similar_limit"},
		{"rollup_5m too short", `
retention: {rollup_5m: 3d}
`, "rollup_5m"},
		{"unknown type", `
targets:
  - {name: a, type: kafka}
`, "unknown type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestDiamondIsNotCycle(t *testing.T) {
	_, err := Parse([]byte(`
targets:
  - {name: db, type: host}
  - {name: a, type: host, depends_on: [db]}
  - {name: b, type: host, depends_on: [db]}
  - {name: app, type: host, depends_on: [a, b]}
`))
	if err != nil {
		t.Fatalf("diamond should be valid: %v", err)
	}
}

func TestTrendWithinDefault(t *testing.T) {
	c, err := Parse([]byte("targets:\n  - {name: h, type: host}\nrules:\n  - {name: d, target: h, metric: disk.used_percent, op: \">\", value: 100, kind: trend}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Rules[0].Within.D() != 24*time.Hour {
		t.Fatalf("within default: %v", c.Rules[0].Within.D())
	}
}

func TestTrendRulesHelper(t *testing.T) {
	rules := []Rule{{Name: "a", Kind: RuleKindThreshold}, {Name: "b", Kind: RuleKindTrend}, {Name: "c", Kind: RuleKindTrend}}
	got := TrendRules(rules)
	if len(got) != 2 || got[0].Name != "b" || got[1].Name != "c" || !got[0].IsTrend() || rules[0].IsTrend() {
		t.Fatalf("TrendRules: %+v", got)
	}
}

func TestRemindEveryAndFailAfter(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	c, err := Load(filepath.Join(filepath.Dir(file), "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	c.Incident.RemindEvery = 0
	if c.Incident.RemindEvery.D() != 0 || c.Heartbeat.FailAfter != 3 {
		t.Fatalf("defaults: remind=%v failAfter=%d", c.Incident.RemindEvery.D(), c.Heartbeat.FailAfter)
	}
	c.Incident.RemindEvery = Duration(5 * time.Minute)
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "remind_every") {
		t.Fatalf("remind_every 5m: %v", err)
	}
	c.Incident.RemindEvery = Duration(2 * time.Hour)
	c.Heartbeat.FailAfter = 0
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "fail_after") {
		t.Fatalf("fail_after 0: %v", err)
	}
	c.Heartbeat.FailAfter = 5
	if err := c.Validate(); err != nil {
		t.Fatalf("valid: %v", err)
	}
}

func TestTargetNameFormat(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	for name, ok := range map[string]bool{"main-db": true, "web.api_2": true, "1d": false, "30m": false, "my db": false, "-x": false, "디비": false} {
		c, err := Load(filepath.Join(filepath.Dir(file), "..", "..", "config.example.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		old := c.Targets[0].Name
		c.Targets[0].Name = name
		for i := range c.Targets {
			for j, d := range c.Targets[i].DependsOn {
				if d == old {
					c.Targets[i].DependsOn[j] = name
				}
			}
		}
		for i := range c.Rules {
			if c.Rules[i].Target == old {
				c.Rules[i].Target = name
			}
		}
		err = c.Validate()
		if got := err == nil || !strings.Contains(err.Error(), "must start with a letter"); got != ok {
			t.Errorf("name %q: ok=%v, err=%v", name, ok, err)
		}
	}
}

func TestPreflight(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	c, err := Load(filepath.Join(filepath.Dir(file), "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	err = c.Preflight(get)
	if err == nil {
		t.Fatal("want missing env errors")
	}
	if !strings.Contains(err.Error(), c.Telegram.TokenEnv) {
		t.Fatalf("token env not reported: %v", err)
	}
	for _, tg := range c.Targets {
		if tg.MySQL != nil && tg.MySQL.DSNEnv != "" && !strings.Contains(err.Error(), tg.MySQL.DSNEnv) {
			t.Fatalf("mysql dsn env not reported: %v", err)
		}
	}
	env[c.Telegram.TokenEnv] = "x"
	for _, tg := range c.Targets {
		if tg.MySQL != nil {
			env[tg.MySQL.DSNEnv] = "x"
		}
		if tg.Redis != nil {
			env[tg.Redis.PasswordEnv] = "x"
			env[tg.Redis.UsernameEnv] = "x"
		}
	}
	if err := c.Preflight(get); err != nil { // heartbeat env unset: not an error
		t.Fatalf("all set: %v", err)
	}
	c.Telegram.ChatIDs = nil
	if err := c.Preflight(get); err == nil || !strings.Contains(err.Error(), "telegram.chat_ids") {
		t.Fatalf("empty chat_ids: %v", err)
	}
}
