// Package config loads and validates the TerseWatch YAML configuration.
// Secrets (Telegram bot token, Anthropic API key, DB/Redis passwords) are
// never read from YAML: only the *name* of an environment variable is.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a time.Duration that unmarshals from strings like "15s", "6h", "7d".
type Duration time.Duration

// D returns the value as time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return fmt.Errorf("duration: %w", err)
	}
	v, err := ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// ParseDuration parses Go durations plus a "d" (day) suffix.
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || days < 0 {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}
	return v, nil
}

// Config is the root configuration.
type Config struct {
	DataDir   string          `yaml:"data_dir"` // SQLite location, default "./data"
	Intervals Intervals       `yaml:"intervals"`
	Retention RetentionConfig `yaml:"retention"`
	Incident  IncidentConfig  `yaml:"incident"`
	Telegram  TelegramConfig  `yaml:"telegram"`
	AI        AIConfig        `yaml:"ai"`
	Report    ReportConfig    `yaml:"report"`
	Heartbeat HeartbeatConfig `yaml:"heartbeat"`
	Change    ChangeConfig    `yaml:"change"`
	Targets   []Target        `yaml:"targets"`
	Rules     []Rule          `yaml:"rules"`
}

// Intervals per collection tier.
type Intervals struct {
	Liveness Duration `yaml:"liveness"` // 10s
	Metrics  Duration `yaml:"metrics"`  // 15s
	Heavy    Duration `yaml:"heavy"`    // 5m
	Stream   Duration `yaml:"stream"`   // 2s (log/marker tail poll)
	Timeout  Duration `yaml:"timeout"`  // per-target collect timeout, 5s
}

// RetentionConfig mirrors domain.Retention.
type RetentionConfig struct {
	Raw           Duration `yaml:"raw"`
	Rollup5m      Duration `yaml:"rollup_5m"`
	Rollup1h      Duration `yaml:"rollup_1h"`
	Changes       Duration `yaml:"changes"`
	EvidenceBlobs Duration `yaml:"evidence_blobs"`
}

// IncidentConfig controls analysis-context assembly.
type IncidentConfig struct {
	ChangeLookback Duration `yaml:"change_lookback"` // 6h
	MetricWindow   Duration `yaml:"metric_window"`   // ±10m
	SimilarLimit   int      `yaml:"similar_limit"`   // 3
	// RemindEvery re-notifies an incident that is still open after each
	// interval ("N시간째 지속 중"). 0 (default) = off; minimum 10m.
	RemindEvery Duration `yaml:"remind_every"`
}

// TelegramConfig. The token itself comes from the env var named TokenEnv.
type TelegramConfig struct {
	TokenEnv       string  `yaml:"token_env"`        // default "TERSEWATCH_TELEGRAM_TOKEN"
	ChatIDs        []int64 `yaml:"chat_ids"`         // alert destinations
	AllowedChatIDs []int64 `yaml:"allowed_chat_ids"` // bot command allowlist; defaults to ChatIDs
	// AllowedUserIDs optionally restricts bot commands to these Telegram user
	// IDs (message.from.id) inside the allowed chats. Empty = any member of an
	// allowed chat (useful to stop arbitrary group members running /resolve or /mute).
	AllowedUserIDs []int64 `yaml:"allowed_user_ids"`
	APIBase        string  `yaml:"api_base"` // default https://api.telegram.org (overridable for tests)
}

// AIConfig. The key comes from the env var named APIKeyEnv; missing => AI disabled.
type AIConfig struct {
	APIKeyEnv         string   `yaml:"api_key_env"` // default "ANTHROPIC_API_KEY"
	Model             string   `yaml:"model"`       // default "claude-sonnet-5-5"
	InputTokenBudget  int      `yaml:"input_token_budget"`
	OutputTokenBudget int      `yaml:"output_token_budget"`
	Timeout           Duration `yaml:"timeout"`        // 60s
	RatePerHour       int      `yaml:"rate_per_hour"`  // 20
	MaxConcurrent     int      `yaml:"max_concurrent"` // 1
	Delay             Duration `yaml:"delay"`          // wait after first alert before analysing, 20s
	ExtraMaskPatterns []string `yaml:"extra_mask_patterns"`
}

// ReportConfig for the morning health report.
type ReportConfig struct {
	Enabled  bool   `yaml:"enabled"`
	At       string `yaml:"at"`       // "08:30" local time
	Timezone string `yaml:"timezone"` // default Local
}

// HeartbeatConfig for an external dead-man's switch (e.g. Healthchecks.io).
// URL comes from the env var named URLEnv because it embeds a secret uuid.
type HeartbeatConfig struct {
	URLEnv   string   `yaml:"url_env"`
	Interval Duration `yaml:"interval"` // 1m
	// FailAfter: after this many consecutive failures of TerseWatch's own
	// critical paths (Telegram sends, storage writes) the heartbeat reports
	// failure instead of success. Default 3.
	FailAfter int `yaml:"fail_after"`
}

// ChangeConfig for change-event-only sources.
type ChangeConfig struct {
	DeployMarkerFile string        `yaml:"deploy_marker_file"` // JSON lines written by `tersewatch deploy-mark`
	WatchFiles       []WatchedFile `yaml:"watch_files"`
}

// WatchedFile is a file whose mtime is watched (contents are never read).
type WatchedFile struct {
	Target string `yaml:"target"`
	Path   string `yaml:"path"`
}

// targetNameRE: target names are typed in bot commands (/mute main-db 1h),
// so they must be one token that can never be mistaken for a duration.
var targetNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,63}$`)

// DefaultAIConfig returns the AI defaults applied to an empty ai section. It
// is the single source of these values (the ai package and its eval tests use it).
func DefaultAIConfig() AIConfig {
	return AIConfig{ //nolint:gosec // G101: APIKeyEnv is the NAME of the env var holding the key, not a credential
		APIKeyEnv:         "ANTHROPIC_API_KEY",
		Model:             "claude-sonnet-5-5",
		InputTokenBudget:  8000,
		OutputTokenBudget: 1024,
		Timeout:           Duration(60 * time.Second),
		RatePerHour:       20,
		MaxConcurrent:     1,
		Delay:             Duration(20 * time.Second),
	}
}

// Preflight reports problems that make a schema-valid config unusable for a
// running daemon: no alert destination, and environment variables the config
// names but the environment leaves empty. It reports every problem at once.
// getenv is os.Getenv in production. Validate is still the schema check.
func (c *Config) Preflight(getenv func(string) string) error {
	var errs []error
	if len(c.Telegram.ChatIDs) == 0 {
		errs = append(errs, errors.New("telegram.chat_ids: at least one chat id is required (alerts have nowhere to go)"))
	}
	need := func(what, env string) {
		if env != "" && strings.TrimSpace(getenv(env)) == "" {
			errs = append(errs, fmt.Errorf("%s: environment variable %s is not set", what, env))
		}
	}
	need("telegram.token_env", c.Telegram.TokenEnv)
	for _, t := range c.Targets {
		switch {
		case t.MySQL != nil:
			need("target "+t.Name+" mysql.dsn_env", t.MySQL.DSNEnv)
		case t.Redis != nil:
			need("target "+t.Name+" redis.password_env", t.Redis.PasswordEnv)
			need("target "+t.Name+" redis.username_env", t.Redis.UsernameEnv)
		}
	}
	// heartbeat.url_env is optional (an unset variable disables the
	// heartbeat); callers may warn about it, it is not an error here.
	return errors.Join(errs...)
}

// MinRemindEvery is the smallest non-zero incident.remind_every.
const MinRemindEvery = 10 * time.Minute

// Rule kinds.
const (
	RuleKindThreshold = "threshold" // fires incidents
	RuleKindTrend     = "trend"     // forecast only: early warnings and the morning report
)

// IsTrend reports whether the rule is a trend (forecast-only) rule.
func (r Rule) IsTrend() bool { return r.Kind == RuleKindTrend }

// TrendRules returns the trend rules, in config order.
func TrendRules(rules []Rule) []Rule {
	var out []Rule
	for _, r := range rules {
		if r.IsTrend() {
			out = append(out, r)
		}
	}
	return out
}

// MaxSimilarLimit is the most similar past incidents fed to alerts and AI (spec: up to 3).
const MaxSimilarLimit = 3

// MinRollup5mRetention keeps enough 5m rollups for "same time last week ±15m"
// baselines (7 days plus margin).
const MinRollup5mRetention = 8 * 24 * time.Hour

// ReservedChangeTarget is the pseudo-target used by the change-event
// collector (config file mtimes, deploy markers); users cannot name a target so.
const ReservedChangeTarget = "change"

// TargetType enumerates supported target types.
type TargetType string

const (
	TypeHost   TargetType = "host"
	TypeHTTP   TargetType = "http"
	TypeMySQL  TargetType = "mysql"
	TypeRedis  TargetType = "redis"
	TypeDocker TargetType = "docker"
	TypeLog    TargetType = "log"
)

// Target is one monitored thing. Only the block matching Type is used.
type Target struct {
	Name      string     `yaml:"name"`
	Type      TargetType `yaml:"type"`
	DependsOn []string   `yaml:"depends_on"`

	Host   *HostTarget   `yaml:"host,omitempty"`
	HTTP   *HTTPTarget   `yaml:"http,omitempty"`
	MySQL  *MySQLTarget  `yaml:"mysql,omitempty"`
	Redis  *RedisTarget  `yaml:"redis,omitempty"`
	Docker *DockerTarget `yaml:"docker,omitempty"`
	Log    *LogTarget    `yaml:"log,omitempty"`
}

// HostTarget options.
type HostTarget struct {
	DiskPaths []string `yaml:"disk_paths"` // default ["/"]
}

// HTTPTarget options.
type HTTPTarget struct {
	URL             string `yaml:"url"`           // health URL
	ActuatorBase    string `yaml:"actuator_base"` // e.g. http://localhost:8080/actuator (optional)
	ExpectStatus    int    `yaml:"expect_status"` // default 200
	InsecureSkipTLS bool   `yaml:"insecure_skip_tls"`
}

// MySQLTarget options. Password via env var only. Account must be read-only.
type MySQLTarget struct {
	DSNEnv   string `yaml:"dsn_env"`   // env var holding the DSN (user:pass@tcp(host:3306)/)
	MaxConns int    `yaml:"max_conns"` // 1..2, default 2 (one reserved for liveness)
}

// RedisTarget options. Password via env var only.
type RedisTarget struct {
	Addr        string `yaml:"addr"`
	UsernameEnv string `yaml:"username_env"` // optional ACL user (read-only ACL recommended)
	PasswordEnv string `yaml:"password_env"`
	DB          int    `yaml:"db"`
	MaxConns    int    `yaml:"max_conns"`   // 1..2, default 2 (one reserved for liveness)
	ScanSample  int    `yaml:"scan_sample"` // keys sampled by SCAN for TTL check, default 100, max 1000
}

// DockerTarget options. Host MUST be a GET-only socket proxy.
type DockerTarget struct {
	Host       string   `yaml:"host"`       // e.g. tcp://127.0.0.1:2375 (docker-socket-proxy)
	Containers []string `yaml:"containers"` // container names to watch (empty = all)
	// TargetMap maps a container name to the TerseWatch target it belongs to
	// (so restarts of container "terselog-app" are attributed to "terselog").
	// Unmapped containers are attributed to this docker target itself; the
	// container name stays in the event detail and metric label.
	TargetMap map[string]string `yaml:"target_map"`
}

// LogTarget options.
type LogTarget struct {
	Path         string   `yaml:"path"`
	Patterns     []string `yaml:"patterns"`       // regexes; default ["\\bERROR\\b"]
	MaxLineBytes int      `yaml:"max_line_bytes"` // default 2048
}

// Rule is a threshold/trend rule.
type Rule struct {
	Name     string   `yaml:"name"`
	Target   string   `yaml:"target"` // target name, or "*" for every target with the metric
	Metric   string   `yaml:"metric"` // metric name; special: "up" (liveness), "log.errors" (error count)
	Op       string   `yaml:"op"`     // ">", ">=", "<", "<=", "==", "!="
	Value    float64  `yaml:"value"`
	For      Duration `yaml:"for"`
	Severity string   `yaml:"severity"` // critical | warning
	Kind     string   `yaml:"kind"`     // RuleKindThreshold (default) | RuleKindTrend (early warning only)
	// Within applies to trend rules: warn when the forecast crosses Value within
	// this horizon (default 24h). Ignored for threshold rules.
	Within Duration `yaml:"within"`
}

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return Parse(b)
}

// Parse parses, defaults and validates YAML bytes.
func Parse(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func setDur(d *Duration, v time.Duration) {
	if *d == 0 {
		*d = Duration(v)
	}
}

func setInt(i *int, v int) {
	if *i == 0 {
		*i = v
	}
}

func setStr(s *string, v string) {
	if *s == "" {
		*s = v
	}
}

func (c *Config) applyDefaults() {
	setStr(&c.DataDir, "./data")
	setDur(&c.Intervals.Liveness, 10*time.Second)
	setDur(&c.Intervals.Metrics, 15*time.Second)
	setDur(&c.Intervals.Heavy, 5*time.Minute)
	setDur(&c.Intervals.Stream, 2*time.Second)
	setDur(&c.Intervals.Timeout, 5*time.Second)

	setDur(&c.Retention.Raw, 48*time.Hour)
	setDur(&c.Retention.Rollup5m, 15*24*time.Hour)
	setDur(&c.Retention.Rollup1h, 90*24*time.Hour)
	setDur(&c.Retention.Changes, 30*24*time.Hour)
	setDur(&c.Retention.EvidenceBlobs, 90*24*time.Hour)

	setDur(&c.Incident.ChangeLookback, 6*time.Hour)
	setDur(&c.Incident.MetricWindow, 10*time.Minute)
	setInt(&c.Incident.SimilarLimit, 3)

	setStr(&c.Telegram.TokenEnv, "TERSEWATCH_TELEGRAM_TOKEN")
	setStr(&c.Telegram.APIBase, "https://api.telegram.org")
	if len(c.Telegram.AllowedChatIDs) == 0 {
		c.Telegram.AllowedChatIDs = append([]int64(nil), c.Telegram.ChatIDs...)
	}

	d := DefaultAIConfig()
	setStr(&c.AI.APIKeyEnv, d.APIKeyEnv)
	setStr(&c.AI.Model, d.Model)
	setInt(&c.AI.InputTokenBudget, d.InputTokenBudget)
	setInt(&c.AI.OutputTokenBudget, d.OutputTokenBudget)
	setDur(&c.AI.Timeout, d.Timeout.D())
	setInt(&c.AI.RatePerHour, d.RatePerHour)
	setInt(&c.AI.MaxConcurrent, d.MaxConcurrent)
	setDur(&c.AI.Delay, d.Delay.D())

	setStr(&c.Report.At, "08:30")
	setDur(&c.Heartbeat.Interval, time.Minute)
	setInt(&c.Heartbeat.FailAfter, 3)

	for i := range c.Targets {
		t := &c.Targets[i]
		switch t.Type {
		case TypeHost:
			if t.Host == nil {
				t.Host = &HostTarget{}
			}
			if len(t.Host.DiskPaths) == 0 {
				t.Host.DiskPaths = []string{"/"}
			}
		case TypeHTTP:
			if t.HTTP != nil {
				setInt(&t.HTTP.ExpectStatus, 200)
			}
		case TypeMySQL:
			if t.MySQL != nil {
				// 2 = one connection reserved for liveness, one for metrics/snapshots.
				setInt(&t.MySQL.MaxConns, 2)
			}
		case TypeRedis:
			if t.Redis != nil {
				setInt(&t.Redis.MaxConns, 2) // one reserved for liveness
				setInt(&t.Redis.ScanSample, 100)
			}
		case TypeLog:
			if t.Log != nil {
				if len(t.Log.Patterns) == 0 {
					t.Log.Patterns = []string{`\bERROR\b`}
				}
				setInt(&t.Log.MaxLineBytes, 2048)
			}
		}
	}
	for i := range c.Rules {
		setStr(&c.Rules[i].Severity, "critical")
		setStr(&c.Rules[i].Kind, RuleKindThreshold)
		if c.Rules[i].IsTrend() {
			setDur(&c.Rules[i].Within, 24*time.Hour)
		}
	}
}

// Validate checks the schema and that depends_on forms a DAG.
func (c *Config) Validate() error {
	var errs []error
	names := map[string]bool{}
	for i, t := range c.Targets {
		if t.Name == "" {
			errs = append(errs, fmt.Errorf("targets[%d]: name is required", i))
			continue
		}
		if names[t.Name] {
			errs = append(errs, fmt.Errorf("target %q: duplicate name", t.Name))
		}
		if t.Name == ReservedChangeTarget {
			errs = append(errs, fmt.Errorf("target %q: name is reserved for change events", t.Name))
		}
		if !targetNameRE.MatchString(t.Name) {
			errs = append(errs, fmt.Errorf("target %q: name must start with a letter and contain only letters, digits, '.', '_' or '-' (used in bot commands like /mute <target> 1h)", t.Name))
		}
		names[t.Name] = true
		if err := t.validate(); err != nil {
			errs = append(errs, fmt.Errorf("target %q: %w", t.Name, err))
		}
	}
	for _, t := range c.Targets {
		for _, d := range t.DependsOn {
			if !names[d] {
				errs = append(errs, fmt.Errorf("target %q: depends_on unknown target %q", t.Name, d))
			}
			if d == t.Name {
				errs = append(errs, fmt.Errorf("target %q: depends on itself", t.Name))
			}
		}
	}
	if err := c.checkCycles(); err != nil {
		errs = append(errs, err)
	}
	for _, t := range c.Targets {
		if t.Type != TypeDocker || t.Docker == nil {
			continue
		}
		for ctr, mapped := range t.Docker.TargetMap {
			if !names[mapped] {
				errs = append(errs, fmt.Errorf("target %q: docker.target_map[%q] = unknown target %q", t.Name, ctr, mapped))
			}
		}
	}
	for _, w := range c.Change.WatchFiles {
		if !names[w.Target] {
			errs = append(errs, fmt.Errorf("change.watch_files %q: unknown target %q", w.Path, w.Target))
		}
	}
	ops := map[string]bool{">": true, ">=": true, "<": true, "<=": true, "==": true, "!=": true}
	ruleNames := map[string]bool{}
	for i, r := range c.Rules {
		if r.Name == "" || r.Metric == "" {
			errs = append(errs, fmt.Errorf("rules[%d]: name and metric are required", i))
		}
		// The rule engine keys its state by rule name, so two rules sharing a
		// name would reset each other and neither would fire.
		if r.Name != "" && ruleNames[r.Name] {
			errs = append(errs, fmt.Errorf("duplicate rule name %q", r.Name))
		}
		ruleNames[r.Name] = true
		if r.For < 0 || r.Within < 0 {
			errs = append(errs, fmt.Errorf("rule %q: for and within must not be negative", r.Name))
		}
		if !ops[r.Op] {
			errs = append(errs, fmt.Errorf("rule %q: invalid op %q", r.Name, r.Op))
		}
		if r.Target != "*" && !names[r.Target] {
			errs = append(errs, fmt.Errorf("rule %q: unknown target %q", r.Name, r.Target))
		}
		if r.Severity != "critical" && r.Severity != "warning" {
			errs = append(errs, fmt.Errorf("rule %q: invalid severity %q", r.Name, r.Severity))
		}
		if r.Kind != RuleKindThreshold && r.Kind != RuleKindTrend {
			errs = append(errs, fmt.Errorf("rule %q: invalid kind %q", r.Name, r.Kind))
		}
	}
	if c.Report.Timezone != "" {
		if _, err := time.LoadLocation(c.Report.Timezone); err != nil {
			errs = append(errs, fmt.Errorf("report.timezone %q: %w", c.Report.Timezone, err))
		}
	}
	if _, err := time.Parse("15:04", c.Report.At); err != nil {
		errs = append(errs, fmt.Errorf("report.at %q: want HH:MM", c.Report.At))
	}
	if d := c.Incident.RemindEvery.D(); d != 0 && d < MinRemindEvery {
		errs = append(errs, fmt.Errorf("incident.remind_every must be 0 (off) or >= %s, got %s", MinRemindEvery, d))
	}
	if c.Heartbeat.FailAfter < 1 {
		errs = append(errs, fmt.Errorf("heartbeat.fail_after must be >= 1, got %d", c.Heartbeat.FailAfter))
	}
	if c.Incident.SimilarLimit < 0 || c.Incident.SimilarLimit > MaxSimilarLimit {
		errs = append(errs, fmt.Errorf("incident.similar_limit must be 0..%d, got %d", MaxSimilarLimit, c.Incident.SimilarLimit))
	}
	if c.Retention.Rollup5m.D() < MinRollup5mRetention {
		errs = append(errs, fmt.Errorf("retention.rollup_5m must be at least %s for last-week baselines, got %s",
			MinRollup5mRetention, c.Retention.Rollup5m.D()))
	}
	if c.AI.MaxConcurrent < 1 || c.AI.RatePerHour < 1 {
		errs = append(errs, errors.New("ai: max_concurrent and rate_per_hour must be >= 1"))
	}
	return errors.Join(errs...)
}

func (t Target) validate() error {
	switch t.Type {
	case TypeHost:
		return nil
	case TypeHTTP:
		if t.HTTP == nil || t.HTTP.URL == "" {
			return errors.New("http.url is required")
		}
		if err := checkURL("http.url", t.HTTP.URL, "http", "https"); err != nil {
			return err
		}
		if t.HTTP.ActuatorBase != "" {
			if err := checkURL("http.actuator_base", t.HTTP.ActuatorBase, "http", "https"); err != nil {
				return err
			}
		}
	case TypeMySQL:
		if t.MySQL == nil || t.MySQL.DSNEnv == "" {
			return errors.New("mysql.dsn_env is required")
		}
		if t.MySQL.MaxConns < 1 || t.MySQL.MaxConns > 2 {
			return fmt.Errorf("mysql.max_conns must be 1..2, got %d", t.MySQL.MaxConns)
		}
	case TypeRedis:
		if t.Redis == nil || t.Redis.Addr == "" {
			return errors.New("redis.addr is required")
		}
		if t.Redis.MaxConns < 1 || t.Redis.MaxConns > 2 {
			return fmt.Errorf("redis.max_conns must be 1..2, got %d", t.Redis.MaxConns)
		}
		if t.Redis.ScanSample < 1 || t.Redis.ScanSample > 1000 {
			return fmt.Errorf("redis.scan_sample must be 1..1000, got %d", t.Redis.ScanSample)
		}
	case TypeDocker:
		if t.Docker == nil || t.Docker.Host == "" {
			return errors.New("docker.host (GET-only socket proxy) is required")
		}
		if strings.HasPrefix(t.Docker.Host, "unix://") {
			return errors.New("docker.host must be a GET-only socket proxy, not the raw docker socket")
		}
		if err := checkURL("docker.host", t.Docker.Host, "tcp", "http", "https"); err != nil {
			return err
		}
	case TypeLog:
		if t.Log == nil || t.Log.Path == "" {
			return errors.New("log.path is required")
		}
		for _, p := range t.Log.Patterns {
			if _, err := regexp.Compile(p); err != nil {
				return fmt.Errorf("log.patterns %q: %w", p, err)
			}
		}
	default:
		return fmt.Errorf("unknown type %q", t.Type)
	}
	return nil
}

func (c *Config) checkCycles() error {
	deps := map[string][]string{}
	for _, t := range c.Targets {
		deps[t.Name] = t.DependsOn
	}
	const (
		white = 0
		grey  = 1
		black = 2
	)
	color := map[string]int{}
	var path []string
	var visit func(n string) error
	visit = func(n string) error {
		switch color[n] {
		case grey:
			return fmt.Errorf("depends_on cycle: %s -> %s", strings.Join(path, " -> "), n)
		case black:
			return nil
		}
		color[n] = grey
		path = append(path, n)
		for _, d := range deps[n] {
			if _, ok := deps[d]; !ok {
				continue
			}
			if err := visit(d); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		color[n] = black
		return nil
	}
	keys := make([]string, 0, len(deps))
	for k := range deps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := visit(k); err != nil {
			return err
		}
	}
	return nil
}

// TargetByName returns the target with the given name.
func (c *Config) TargetByName(name string) (Target, bool) {
	for _, t := range c.Targets {
		if t.Name == name {
			return t, true
		}
	}
	return Target{}, false
}

// checkURL validates that raw parses as an absolute URL with one of schemes and a host.
func checkURL(field, raw string, schemes ...string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: invalid URL", field) // never echo raw: it may embed credentials
	}
	if u.Host == "" {
		return fmt.Errorf("%s: URL needs a host", field)
	}
	for _, sc := range schemes {
		if u.Scheme == sc {
			return nil
		}
	}
	return fmt.Errorf("%s: scheme %q not allowed (want %s)", field, u.Scheme, strings.Join(schemes, ", "))
}
