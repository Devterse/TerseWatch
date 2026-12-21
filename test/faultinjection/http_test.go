//go:build integration

package faultinjection

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/collector/change"
)

// appTarget is the "app" HTTP target probing healthURL.
func appTarget(healthURL string) string {
	return fmt.Sprintf(`  - name: app
    type: http
    http:
      url: %s
`, healthURL)
}

// app5xxRule fires when the app's health endpoint answers 5xx for 3s.
const app5xxRule = `  - name: app_5xx
    target: app
    metric: http.status
    op: ">="
    value: 500
    for: 3s
`

// Scenario 4: k6 drives steady traffic at the app; a 5xx burst (a broken
// dependency, simulated by a switch) makes most API calls fail, the app's
// health endpoint reports the error rate it observes, app_5xx fires, and
// recovers once the burst ends while load continues.
func TestHTTPFiveXXBurstUnderLoad(t *testing.T) {
	app := newBurstApp(t)
	p := startPipeline(t, scenario{Targets: appTarget(app.srv.URL + "/health"), Rules: app5xxRule})

	k6 := startK6(t, "http_burst.js", app.srv.URL, map[string]string{"VUS": "10", "DURATION": "45s"})
	waitUntil(t, startTimeout, "k6 traffic to reach the app", func() bool { return app.requests.Load() > 50 })
	if n := len(p.texts()); n != 0 {
		t.Fatalf("messages before the burst:\n%s", p.dump())
	}

	app.failing.Store(true)
	id, alert := p.waitAlert(t, "root cause: app", "app_5xx")
	t.Logf("alert #%d:\n%s", id, alert)

	app.failing.Store(false)
	rec := p.waitRecovery(t, id, "root cause: app", "지속 시간:")
	t.Logf("recovery:\n%s", rec)

	k6.wait(t, 2*time.Minute)
	if f := app.failures.Load(); f == 0 {
		t.Error("k6 never hit a failing API call: the burst was not load-driven")
	}
	p.assertSilentAbout(t, unrelatedTarget)
}

// Scenario 5: a deploy marker written by `tersewatch deploy-mark` right
// before the failure appears under "최근 변경" in the alert, so the
// suspicious deploy is visible without AI.
func TestDeployMarkerAppearsInAlert(t *testing.T) {
	app := newBurstApp(t)
	markers := filepath.Join(t.TempDir(), "deploy-markers.jsonl")
	p := startPipeline(t, scenario{
		Targets: appTarget(app.srv.URL + "/health"),
		Rules:   app5xxRule,
		Change:  "change:\n  deploy_marker_file: " + markers + "\n",
	})

	// What the deploy-mark subcommand does.
	if err := change.AppendDeployMark(markers, change.DeployMark{Target: "app", Version: "v1.4.2", Commit: "abc1234def5678"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 30*time.Second, "the deploy event to be stored", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		evs, err := p.store.ChangesBetween(ctx, []string{"app"}, time.Now().Add(-time.Hour), time.Now().Add(time.Minute))
		return err == nil && len(evs) > 0
	})

	// The bad release starts failing: drive errors so /health reports 500.
	app.failing.Store(true)
	stop := app.selfTraffic(t)
	id, alert := p.waitAlert(t, "root cause: app", "최근 변경:", "app 배포 v1.4.2 (abc1234)")
	t.Logf("alert #%d:\n%s", id, alert)

	app.failing.Store(false)
	p.waitRecovery(t, id, "root cause: app")
	stop()
	p.assertSilentAbout(t, unrelatedTarget)
}

// burstApp serves /api (fails with 503 while failing is set) and /health,
// which answers 500 when more than half of the /api calls of the last 2s
// failed — the health reflects real traffic, not the switch.
type burstApp struct {
	srv      *httptest.Server
	failing  atomic.Bool
	requests atomic.Int64
	failures atomic.Int64

	mu     sync.Mutex
	recent []callResult
}

type callResult struct {
	at time.Time
	ok bool
}

const healthWindow = 2 * time.Second

func newBurstApp(t *testing.T) *burstApp {
	t.Helper()
	a := &burstApp{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		a.requests.Add(1)
		ok := !a.failing.Load()
		a.record(ok)
		if !ok {
			a.failures.Add(1)
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		if a.errorRate() > 0.5 {
			http.Error(w, "error rate high", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	a.srv = httptest.NewServer(mux)
	t.Cleanup(a.srv.Close)
	return a
}

func (a *burstApp) record(ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.recent = append(a.prune(now), callResult{at: now, ok: ok})
}

// prune drops results older than healthWindow. Caller holds mu.
func (a *burstApp) prune(now time.Time) []callResult {
	i := 0
	for i < len(a.recent) && now.Sub(a.recent[i].at) > healthWindow {
		i++
	}
	return a.recent[i:]
}

func (a *burstApp) errorRate() float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recent = a.prune(time.Now())
	if len(a.recent) == 0 {
		return 0
	}
	bad := 0
	for _, r := range a.recent {
		if !r.ok {
			bad++
		}
	}
	return float64(bad) / float64(len(a.recent))
}

// selfTraffic calls /api a few times per second from the test (scenario 5
// does not need k6's load, only some traffic) until stopped.
func (a *burstApp) selfTraffic(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				rctx, rcancel := context.WithTimeout(ctx, time.Second)
				req, err := http.NewRequestWithContext(rctx, http.MethodGet, a.srv.URL+"/api", nil)
				if err == nil {
					if resp, err := a.srv.Client().Do(req); err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
				}
				rcancel()
			}
		}
	}()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); wg.Wait() }) }
	t.Cleanup(stop)
	return stop
}
