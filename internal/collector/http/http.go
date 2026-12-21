// Package httpcollector checks an HTTP endpoint (liveness tier) and, when an
// actuator base URL is configured, collects Spring Boot Actuator metrics
// (metrics tier). Only bounded, read-only GET requests are issued.
package httpcollector

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

const (
	maxProbeBody    = 64 << 10 // liveness body drained at most
	maxJSONBody     = 1 << 20  // actuator JSON responses
	maxRedirects    = 3
	unavailableWait = 10 * time.Minute // re-probe a 404 actuator metric after this
	maxHealthComps  = 20
)

// New builds the TargetSet of an http target: a liveness collector for URL
// and, if ActuatorBase is set, an actuator metrics collector + Snapshotter.
func New(t config.Target, iv config.Intervals) (domain.TargetSet, error) {
	if t.Name == "" {
		return domain.TargetSet{}, errors.New("http: target name is required")
	}
	if t.HTTP == nil || t.HTTP.URL == "" {
		return domain.TargetSet{}, fmt.Errorf("http target %q: url is required", t.Name)
	}
	if err := checkURL(t.HTTP.URL); err != nil {
		return domain.TargetSet{}, fmt.Errorf("http target %q: url: %w", t.Name, err)
	}
	client := newClient(t.HTTP.InsecureSkipTLS)
	expect := t.HTTP.ExpectStatus
	if expect == 0 {
		expect = http.StatusOK
	}
	probe := &Probe{target: t.Name, url: t.HTTP.URL, expect: expect, client: client, now: time.Now}
	ts := domain.TargetSet{
		Target:     t.Name,
		Collectors: []domain.ScheduledCollector{collector.Entry(probe, t.Name, domain.TierLiveness, iv)},
		Close:      func() error { client.CloseIdleConnections(); return nil },
	}
	if t.HTTP.ActuatorBase != "" {
		if err := checkURL(t.HTTP.ActuatorBase); err != nil {
			return domain.TargetSet{}, fmt.Errorf("http target %q: actuator_base: %w", t.Name, err)
		}
		a := newActuator(t.Name, t.HTTP.ActuatorBase, client)
		a.reportTLS = actuatorReportsTLS(t.HTTP.URL, t.HTTP.ActuatorBase)
		ts.Collectors = append(ts.Collectors, collector.Entry(a, t.Name, domain.TierMetrics, iv))
		ts.Snapshotter = a
	}
	return ts, nil
}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("invalid url")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("missing host")
	}
	return nil
}

// actuatorReportsTLS reports whether the actuator collector must report the
// certificate of its /health hop: whenever actuator_base is https, except
// when the liveness URL already reaches the same host and port over https
// (the probe reports that series). A plain-http URL never measures a
// certificate, so an https actuator on the same host (another port) is
// measured by the actuator.
func actuatorReportsTLS(rawURL, rawActuator string) bool {
	a, err := url.Parse(rawActuator)
	if err != nil || !strings.EqualFold(a.Scheme, "https") {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return true
	}
	return hostLabel(u) != hostLabel(a)
}

func newClient(insecure bool) *http.Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        2,
		MaxIdleConnsPerHost: 1,
		MaxConnsPerHost:     2,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit opt-in per target
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

// get performs a read-only GET and returns status and at most limit body bytes.
func get(ctx context.Context, c *http.Client, rawURL string, limit int64) (int, []byte, error) {
	f, err := fetch(ctx, c, rawURL, limit)
	return f.status, f.body, err
}

// fetch is get that also returns the TLS state of every https hop of the
// redirect chain (zero fetched when the request fails before a response
// arrives).
func fetch(ctx context.Context, c *http.Client, rawURL string, limit int64) (fetched, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fetched{}, fmt.Errorf("build request: %w", redact(err))
	}
	req.Header.Set("User-Agent", "tersewatch")
	req.Header.Set("Accept", "application/json, */*;q=0.5")
	resp, err := c.Do(req)
	if err != nil {
		return fetched{}, fmt.Errorf("GET %s: %w", safeURL(rawURL), redact(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	f := newFetched(resp, nil)
	if err != nil {
		return f, fmt.Errorf("read body %s: %w", safeURL(rawURL), redact(err))
	}
	f.body = body
	// Drain a little more so the connection can be reused, but stay bounded.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProbeBody))
	return f, nil
}

// safeURL drops userinfo and query (may carry credentials/tokens) for logs.
func safeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// redact strips the URL from *url.Error (it is already reported via safeURL).
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

// ---------------------------------------------------------------------------
// Liveness probe
// ---------------------------------------------------------------------------

// Probe is the liveness-tier collector of an http target.
type Probe struct {
	target string
	url    string
	expect int
	client *http.Client
	now    func() time.Time
	certs  certEmitter
}

// Name implements domain.Collector.
func (p *Probe) Name() string { return "http:" + p.target + ":liveness" }

// Collect GETs the URL. A network error returns a result with Up=false and
// the error; a wrong status returns Up=false without error.
func (p *Probe) Collect(ctx context.Context) (domain.CollectResult, error) {
	start := p.now()
	res := domain.CollectResult{Target: p.target, Tier: domain.TierLiveness, At: start}
	f, err := fetch(ctx, p.client, p.url, maxProbeBody)
	latency := p.now().Sub(start)
	up := err == nil && f.status == p.expect
	res.Up = &up
	// The certificates are known once a response arrived, even if reading
	// the body then failed.
	res.Metrics = append(res.Metrics, p.certs.metrics(p.target, f, start)...)
	if err != nil {
		return res, fmt.Errorf("http %s: %w", p.target, err)
	}
	res.Metrics = append(res.Metrics,
		domain.Metric{Target: p.target, Name: "http.status", Value: float64(f.status), At: start},
		domain.Metric{Target: p.target, Name: "http.latency_ms", Value: float64(latency.Microseconds()) / 1000, Unit: "ms", At: start},
	)
	return res, nil
}
