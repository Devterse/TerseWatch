package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

const testKey = "sk-ant-test-key-DO-NOT-LEAK-0123456789"

// fakeAnthropic is an httptest Messages API.
type fakeAnthropic struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
	calls  atomic.Int32
	status int
	reply  func() string // JSON body for 200
	delay  time.Duration
}

func newFake(t *testing.T) *fakeAnthropic {
	t.Helper()
	f := &fakeAnthropic{status: 200}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies = append(f.bodies, string(b))
		status, reply, delay := f.status, f.reply, f.delay
		f.mu.Unlock()
		if r.URL.Path != "/v1/messages" {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("X-Api-Key") != testKey {
			http.Error(w, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`, http.StatusUnauthorized)
			return
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if status != 200 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"boom"}}`))
			return
		}
		body := `{}`
		if reply != nil {
			body = reply()
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAnthropic) lastBody(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		t.Fatal("no request received")
	}
	return f.bodies[len(f.bodies)-1]
}

// userPromptOf extracts the user message text from a Messages API request body.
func userPromptOf(t *testing.T, body string) string {
	t.Helper()
	var req struct {
		Messages []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil || len(req.Messages) == 0 || len(req.Messages[0].Content) == 0 {
		t.Fatalf("bad request body: %v", err)
	}
	return req.Messages[0].Content[0].Text
}

func messageJSON(content ...string) string {
	return `{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[` +
		strings.Join(content, ",") + `],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":20}}`
}

func toolUse(input string) string {
	return `{"type":"tool_use","id":"toolu_1","name":"report_root_cause","input":` + input + `}`
}

func textBlock(s string) string {
	b, _ := json.Marshal(s)
	return `{"type":"text","text":` + string(b) + `}`
}

const goodInput = `{"cause":"terselog v1.4.2 배포 후 main-db 커넥션 포화","confidence":"high",
"citations":[{"evidence_id":"E3","claim":"인시던트 2h 전 배포"},{"evidence_id":"E4","claim":"평소 35 대비 148"},{"evidence_id":"E77","claim":"없는 증거"}],
"speculations":[],"immediate_actions":["v1.4.1 롤백 검토"],"permanent_fixes":["커넥션 풀 크기 검토"],"insufficient":false,"next_checks":[]}`

func testCfg() config.AIConfig {
	return config.AIConfig{Model: "claude-sonnet-5-5", InputTokenBudget: 8000, OutputTokenBudget: 1024,
		Timeout: config.Duration(5 * time.Second), RatePerHour: 100, MaxConcurrent: 2}
}

func newTestAnalyzer(t *testing.T, f *fakeAnthropic, cfg config.AIConfig, opts ...Option) domain.Analyzer {
	t.Helper()
	opts = append([]Option{WithBaseURL(f.srv.URL), WithHTTPClient(f.srv.Client()), WithMaxRetries(0)}, opts...)
	a, err := NewAnalyzer(cfg, testKey, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestDisabledAnalyzer(t *testing.T) {
	a, err := NewAnalyzer(testCfg(), "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := a.Analyze(context.Background(), sampleContext())
	if err != nil || !res.Disabled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if _, ok := a.(disabledAnalyzer); !ok {
		t.Fatalf("expected disabledAnalyzer, got %T", a)
	}
}

func TestNewInvalidMaskPatternFailsClosed(t *testing.T) {
	f := newFake(t)
	cfg := testCfg()
	cfg.ExtraMaskPatterns = []string{"("}
	a, err := NewAnalyzer(cfg, testKey, WithBaseURL(f.srv.URL))
	if err == nil || a != nil {
		t.Fatalf("NewAnalyzer = %v, %v; want nil analyzer and an error", a, err)
	}
	// The caller (cmd/tersewatch) adds the "ai: " prefix; the error itself
	// must not, or startup prints "ai: ai: extra mask pattern …".
	if got := err.Error(); !strings.HasPrefix(got, "extra mask pattern #1: ") {
		t.Fatalf("err = %q", got)
	}
	if f.calls.Load() != 0 {
		t.Fatal("must not call API with broken masker")
	}
}

func TestAnalyzeToolUse(t *testing.T) {
	f := newFake(t)
	f.reply = func() string { return messageJSON(toolUse(goodInput)) }
	a := newTestAnalyzer(t, f, testCfg())
	res, err := a.Analyze(context.Background(), sampleContext())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Structured || res.Confidence != domain.ConfidenceHigh || len(res.Citations) != 2 {
		t.Fatalf("%+v", res)
	}
	for _, c := range res.Citations {
		if c.EvidenceID == "E77" {
			t.Fatal("invalid citation kept")
		}
	}

	var req map[string]any
	if err := json.Unmarshal([]byte(f.lastBody(t)), &req); err != nil {
		t.Fatal(err)
	}
	if req["model"] != "claude-sonnet-5-5" || req["max_tokens"].(float64) != 1024 {
		t.Fatalf("model/max_tokens: %v %v", req["model"], req["max_tokens"])
	}
	tools := req["tools"].([]any)
	tool := tools[0].(map[string]any)
	if tool["name"] != toolName || tool["strict"] != true {
		t.Fatalf("tool %v", tool)
	}
	schema := tool["input_schema"].(map[string]any)
	if schema["additionalProperties"] != false {
		t.Fatalf("schema %v", schema)
	}
	// claude-sonnet-5-5 rejects forced tool choice -> auto + between_tools
	tc := req["tool_choice"].(map[string]any)
	if tc["type"] != "auto" || tc["disable_parallel_tool_use"] != true {
		t.Fatalf("tool_choice %v", tc)
	}
	if th := req["thinking"].(map[string]any); th["type"] != "between_tools" {
		t.Fatalf("thinking %v", th)
	}
	sys := req["system"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(sys, "증거 ID만") {
		t.Fatal("system prompt not sent")
	}
}

func TestAnalyzeForcedToolChoiceForSupportingModel(t *testing.T) {
	f := newFake(t)
	f.reply = func() string { return messageJSON(toolUse(goodInput)) }
	cfg := testCfg()
	cfg.Model = "claude-opus-4-8"
	a := newTestAnalyzer(t, f, cfg)
	if _, err := a.Analyze(context.Background(), sampleContext()); err != nil {
		t.Fatal(err)
	}
	var req map[string]any
	_ = json.Unmarshal([]byte(f.lastBody(t)), &req)
	tc := req["tool_choice"].(map[string]any)
	if tc["type"] != "tool" || tc["name"] != toolName {
		t.Fatalf("tool_choice %v", tc)
	}
	if th := req["thinking"].(map[string]any); th["type"] != "disabled" {
		t.Fatalf("thinking %v", th)
	}
}

func TestSupportsForcedToolChoice(t *testing.T) {
	for m, want := range map[string]bool{
		"claude-opus-5-5": false, "claude-sonnet-5-5": false, "claude-fable-5-2": false, "claude-fable-5": false,
		"claude-opus-4-8": true, "claude-sonnet-4-6": true, "claude-haiku-4-5": true, "claude-opus-5": true,
		"claude-sonnet-5": true, "claude-future-9": false,
	} {
		if got := supportsForcedToolChoice(m); got != want {
			t.Errorf("%s: got %v want %v", m, got, want)
		}
	}
}

func TestAnalyzeTextOnlyFallback(t *testing.T) {
	f := newFake(t)
	f.reply = func() string { return messageJSON(textBlock("원인은 디스크 고갈로 보입니다.")) }
	res, err := newTestAnalyzer(t, f, testCfg()).Analyze(context.Background(), sampleContext())
	if err != nil {
		t.Fatal(err)
	}
	if res.Structured || !strings.Contains(res.RawText, "디스크 고갈") {
		t.Fatalf("%+v", res)
	}
}

func TestAnalyzeMalformedToolInput(t *testing.T) {
	f := newFake(t)
	f.reply = func() string {
		return messageJSON(textBlock("부분 설명"), toolUse(`{"cause":["not","a","string"],"confidence":"high"}`))
	}
	res, err := newTestAnalyzer(t, f, testCfg()).Analyze(context.Background(), sampleContext())
	if err != nil {
		t.Fatal(err)
	}
	if res.Structured || res.RawText != "부분 설명" {
		t.Fatalf("%+v", res)
	}
}

func TestAnalyzeAllInvalidCitations(t *testing.T) {
	f := newFake(t)
	f.reply = func() string {
		return messageJSON(toolUse(`{"cause":"x","confidence":"high","citations":[{"evidence_id":"E500","claim":"?"}],"speculations":[],"immediate_actions":[],"permanent_fixes":[],"insufficient":false,"next_checks":[]}`))
	}
	res, err := newTestAnalyzer(t, f, testCfg()).Analyze(context.Background(), sampleContext())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Structured || len(res.Citations) != 0 || res.Confidence != domain.ConfidenceLow {
		t.Fatalf("%+v", res)
	}
}

func TestAnalyzeCitationOfTruncatedEvidenceIsDropped(t *testing.T) {
	f := newFake(t)
	// E10 (redis info, lowest priority) will be cut by the tiny budget.
	f.reply = func() string {
		return messageJSON(toolUse(`{"cause":"x","confidence":"medium","citations":[{"evidence_id":"E10","claim":"redis"},{"evidence_id":"E1","claim":"rule"}],"speculations":[],"immediate_actions":[],"permanent_fixes":[],"insufficient":false,"next_checks":[]}`))
	}
	cfg := testCfg()
	cfg.InputTokenBudget = 500
	ic := sampleContext()
	for i := 5; i < len(ic.Evidence); i++ { // E6..E10 large enough to overflow 500 tokens
		ic.Evidence[i].Summary += " " + strings.Repeat("가", 300)
	}
	res, err := newTestAnalyzer(t, f, cfg).Analyze(context.Background(), ic)
	if err != nil {
		t.Fatal(err)
	}
	body := userPromptOf(t, f.lastBody(t))
	if !strings.Contains(body, "[E1]") || strings.Contains(body, "[E10]") {
		t.Fatal("E10 expected to be truncated away")
	}
	if len(res.Citations) != 1 || res.Citations[0].EvidenceID != "E1" {
		t.Fatalf("citations %+v", res.Citations)
	}
}

func TestAnalyzeHTTPErrors(t *testing.T) {
	for _, status := range []int{429, 500, 529} {
		f := newFake(t)
		f.status = status
		_, err := newTestAnalyzer(t, f, testCfg()).Analyze(context.Background(), sampleContext())
		if err == nil {
			t.Fatalf("status %d: expected error", status)
		}
		if strings.Contains(err.Error(), testKey) {
			t.Fatalf("API key leaked in error: %v", err)
		}
	}
}

func TestAnalyzeTimeout(t *testing.T) {
	f := newFake(t)
	f.delay = 2 * time.Second
	cfg := testCfg()
	cfg.Timeout = config.Duration(100 * time.Millisecond)
	start := time.Now()
	_, err := newTestAnalyzer(t, f, cfg).Analyze(context.Background(), sampleContext())
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Logf("error (not DeadlineExceeded-wrapped): %v", err)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("timeout not enforced: %v", time.Since(start))
	}
}

// TestNoSecretReachesServer asserts on the raw request body received by the
// fake Anthropic server.
func TestNoSecretReachesServer(t *testing.T) {
	f := newFake(t)
	f.reply = func() string { return messageJSON(toolUse(goodInput)) }
	cfg := testCfg()
	cfg.ExtraMaskPatterns = []string{`CUSTOM-[0-9]+`}
	ic := sampleContext()
	ic.Incident.Summary += " 신고자 reporter@example.com, CUSTOM-9911"
	ic.Incident.Alerts[0].Message += " from 10.1.2.3"
	ic.Evidence = append(ic.Evidence,
		domain.EvidenceItem{ID: "E11", Kind: domain.EvidenceChange, Target: "terselog",
			Summary: "config_change /etc/app/db.env mtime; DATABASE_URL=mysql://app:DsnPassw0rd@10.9.8.7/app", Priority: domain.PriorityChange},
		domain.EvidenceItem{ID: "E12", Kind: domain.EvidenceSimilarIncident, Target: "main-db",
			Summary: "#12 해결: Authorization: Bearer ResolutionBearerTok3n 재발급, 고객 010-9876-5432", Priority: domain.PrioritySimilar},
		domain.EvidenceItem{ID: "E13", Kind: domain.EvidenceLog, Target: "terselog",
			Summary: "ERROR login failed jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJlX2hlcmU card 4111111111111111 rrn 850505-2345678", Priority: domain.PriorityLog},
	)
	ic.Evidence = append(ic.Evidence,
		domain.EvidenceItem{ID: "E14", Kind: domain.EvidenceChange, Target: "terselog",
			Summary: "config_change: DB_DSN app:GoDsnLeak1@tcp(db:3306)/app, CACHE_URL redis://:RedisUrlLeak2@cache:6379", Priority: domain.PriorityChange},
		domain.EvidenceItem{ID: "E15", Kind: domain.EvidenceQuery, Target: "main-db",
			Summary: "ALTER USER 'app'@'%' IDENTIFIED BY 'IdentLeak3'; CREATE USER ro IDENTIFIED BY \"IdentLeak4\"", Priority: domain.PriorityLockOrQ},
		domain.EvidenceItem{ID: "E16", Kind: domain.EvidenceSimilarIncident, Target: "main-db",
			Summary: "#9 해결: mysqladmin --password CliLeak5 flush-hosts; mysql --password=CliLeak6; mysql -uroot -pCliLeak7; 담당 01055556666", Priority: domain.PrioritySimilar},
		domain.EvidenceItem{ID: "E17", Kind: domain.EvidenceRedisInfo, Target: "cache",
			Summary: "slowlog: AUTH default RedisAuthLeak8 / CONFIG SET requirepass RequirepassLeak9 / masterauth MasterauthLeak10", Priority: domain.PriorityOther},
		domain.EvidenceItem{ID: "E18", Kind: domain.EvidenceSimilarIncident, Target: "cache",
			Summary: "#7 해결: redis-cli -h cache -a RedisCliLeak11 info; redis-cli --pass RedisCliLeak12 ping; redis-cli -u redis://:RedisCliLeak13@cache:6379 ping", Priority: domain.PrioritySimilar},
		domain.EvidenceItem{ID: "E19", Kind: domain.EvidenceChange, Target: "terselog",
			Summary: "config_change tls.key: -----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAPemLeak14abcdef\nPemLeak15ghijkl==\n-----END RSA PRIVATE KEY-----", Priority: domain.PriorityChange},
		domain.EvidenceItem{ID: "E20", Kind: domain.EvidenceLock, Target: "main-db",
			Summary: `mysql lock wait: thread 8812 waiting 38s blocked by thread 8121 on shop.orders waiting_sql="UPDATE orders SET payer_email = 'SqlLeak16@example.com', memo = 'SqlLeak17' WHERE id = 99812" blocking_sql="UPDATE orders SET status = 'SqlLeak18' WHERE created_at < '2026-08-01'"`, Priority: domain.PriorityLockOrQ},
	)
	if _, err := newTestAnalyzer(t, f, cfg).Analyze(context.Background(), ic); err != nil {
		t.Fatal(err)
	}
	body := f.lastBody(t)
	for _, secret := range []string{
		"ChangeDetailSecret99", "ops-lead@example.com", "victim@example.com", "reporter@example.com",
		"CUSTOM-9911", "10.1.2.3", "DsnPassw0rd", "10.9.8.7", "ResolutionBearerTok3n", "010-9876-5432",
		"eyJhbGciOiJIUzI1NiJ9", "4111111111111111", "850505-2345678", testKey,
		"GoDsnLeak1", "RedisUrlLeak2", "IdentLeak3", "IdentLeak4", "CliLeak5", "CliLeak6", "CliLeak7",
		"01055556666", "RedisAuthLeak8", "RequirepassLeak9", "MasterauthLeak10",
		"RedisCliLeak11", "RedisCliLeak12", "RedisCliLeak13", "PemLeak14", "PemLeak15", "SqlLeak16", "SqlLeak17", "SqlLeak18",
	} {
		if strings.Contains(body, secret) {
			t.Errorf("secret %q reached the API", secret)
		}
	}
	// Raw ChangeEvent.Detail / SimilarIncident.Resolution structs are never
	// serialised: only the evidence summaries are rendered.
	if strings.Contains(body, `"detail"`) || strings.Contains(body, `"resolution"`) {
		t.Error("raw context structs leaked into body")
	}
	prompt := userPromptOf(t, body)
	if !strings.Contains(prompt, "[E3]") || !strings.Contains(prompt, "[E11]") || !strings.Contains(prompt, "<redacted>") {
		t.Errorf("expected masked evidence in prompt: %s", prompt)
	}
	// Masking keeps the SQL structure the diagnosis needs.
	for _, keep := range []string{
		`waiting_sql="UPDATE orders SET payer_email = '?', memo = '?' WHERE id = 99812"`,
		`blocking_sql="UPDATE orders SET status = '?' WHERE created_at < '?'"`,
		"<private-key>",
	} {
		if !strings.Contains(prompt, keep) {
			t.Errorf("prompt lost %q:\n%s", keep, prompt)
		}
	}
}

func TestRateLimit(t *testing.T) {
	f := newFake(t)
	f.reply = func() string { return messageJSON(toolUse(goodInput)) }
	cfg := testCfg()
	cfg.RatePerHour = 3
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	a := newTestAnalyzer(t, f, cfg, WithClock(clock), WithPerIncidentLimit(0))
	ic := sampleContext()
	for i := 0; i < 3; i++ {
		ic.Incident.ID = int64(100 + i)
		if _, err := a.Analyze(context.Background(), ic); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if _, err := a.Analyze(context.Background(), ic); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if f.calls.Load() != 3 {
		t.Fatalf("calls %d", f.calls.Load())
	}
	mu.Lock()
	now = now.Add(20 * time.Minute) // 3/h -> one token per 20m
	mu.Unlock()
	if _, err := a.Analyze(context.Background(), ic); err != nil {
		t.Fatalf("after refill: %v", err)
	}
}

func TestPerIncidentLimit(t *testing.T) {
	f := newFake(t)
	f.reply = func() string { return messageJSON(toolUse(goodInput)) }
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	a := newTestAnalyzer(t, f, testCfg(), WithClock(clock), WithPerIncidentLimit(2))
	ic := sampleContext()
	for i := 0; i < 2; i++ {
		if _, err := a.Analyze(context.Background(), ic); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Analyze(context.Background(), ic); !errors.Is(err, ErrIncidentLimit) {
		t.Fatalf("expected ErrIncidentLimit, got %v", err)
	}
	ic.Incident.ID = 43
	if _, err := a.Analyze(context.Background(), ic); err != nil {
		t.Fatalf("other incident: %v", err)
	}
	mu.Lock()
	now = now.Add(61 * time.Minute)
	mu.Unlock()
	ic.Incident.ID = 42
	if _, err := a.Analyze(context.Background(), ic); err != nil {
		t.Fatalf("after window: %v", err)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	var inFlight, peak atomic.Int32
	f := newFake(t)
	f.reply = func() string {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		inFlight.Add(-1)
		return messageJSON(toolUse(goodInput))
	}
	cfg := testCfg()
	cfg.MaxConcurrent = 2
	cfg.RatePerHour = 1000
	a := newTestAnalyzer(t, f, cfg, WithPerIncidentLimit(0))
	var wg sync.WaitGroup
	var errs atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ic := sampleContext()
			ic.Incident.ID = int64(i)
			if _, err := a.Analyze(context.Background(), ic); err != nil {
				errs.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if errs.Load() != 0 {
		t.Fatalf("%d errors", errs.Load())
	}
	if p := peak.Load(); p > 2 || p < 1 {
		t.Fatalf("peak concurrency %d", p)
	}
	if f.calls.Load() != 8 {
		t.Fatalf("calls %d", f.calls.Load())
	}
}

func TestConcurrencyWaitHonoursContext(t *testing.T) {
	f := newFake(t)
	f.delay = 500 * time.Millisecond
	f.reply = func() string { return messageJSON(toolUse(goodInput)) }
	cfg := testCfg()
	cfg.MaxConcurrent = 1
	a := newTestAnalyzer(t, f, cfg, WithPerIncidentLimit(0))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.Analyze(context.Background(), sampleContext())
	}()
	for f.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ic := sampleContext()
	ic.Incident.ID = 7
	if _, err := a.Analyze(ctx, ic); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy, got %v", err)
	}
	<-done
}

// A request rejected with ErrBusy must not spend a rate-limit token.
func TestBusyDoesNotSpendRateToken(t *testing.T) {
	f := newFake(t)
	f.delay = 300 * time.Millisecond
	f.reply = func() string { return messageJSON(toolUse(goodInput)) }
	cfg := testCfg()
	cfg.MaxConcurrent = 1
	cfg.RatePerHour = 2
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := newTestAnalyzer(t, f, cfg, WithPerIncidentLimit(0), WithClock(func() time.Time { return now }))
	done := make(chan error, 1)
	go func() {
		_, err := a.Analyze(context.Background(), sampleContext())
		done <- err
	}()
	for f.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := a.Analyze(ctx, sampleContext())
		cancel()
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("busy attempt %d: %v", i, err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.delay = 0
	f.mu.Unlock()
	// 1 of 2 tokens used; the 3 busy rejections must not have spent any.
	if _, err := a.Analyze(context.Background(), sampleContext()); err != nil {
		t.Fatalf("second token should remain: %v", err)
	}
	if _, err := a.Analyze(context.Background(), sampleContext()); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited after 2 calls, got %v", err)
	}
}

func TestCancelledContextNoCall(t *testing.T) {
	f := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newTestAnalyzer(t, f, testCfg()).Analyze(ctx, sampleContext()); err == nil {
		t.Fatal("expected error")
	}
	if f.calls.Load() != 0 {
		t.Fatal("no call expected")
	}
}

// stubClient lets in-package tests assert the masked request without HTTP.
type stubClient struct{ got claudeRequest }

func (s *stubClient) create(_ context.Context, r claudeRequest) (modelReply, error) {
	s.got = r
	return modelReply{ToolInput: json.RawMessage(goodInput)}, nil
}

func TestPipelineMasksBeforeClient(t *testing.T) {
	st := &stubClient{}
	a, err := NewAnalyzer(testCfg(), testKey, func(o *options) { o.client = st })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Analyze(context.Background(), sampleContext()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(st.got.UserPrompt, "victim@example.com") || !strings.Contains(st.got.UserPrompt, "'?'") {
		t.Fatalf("prompt not masked:\n%s", st.got.UserPrompt)
	}
	if st.got.MaxTokens != 1024 || st.got.Model != "claude-sonnet-5-5" {
		t.Fatalf("%+v", st.got)
	}
}
