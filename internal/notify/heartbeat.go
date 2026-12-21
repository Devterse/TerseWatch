package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/textutil"
)

// maxFailBodyBytes bounds the reason sent with a /fail ping.
const maxFailBodyBytes = 1000

// Heartbeat pings an external dead-man's switch URL (e.g. Healthchecks.io)
// periodically. The URL embeds a secret and is never logged.
type Heartbeat struct {
	url      string
	interval time.Duration
	timeout  time.Duration
	hc       *http.Client
	log      *slog.Logger
	health   func() (healthy bool, reason string) // nil: always healthy
	mask     func(string) string
}

// HeartbeatOption configures a Heartbeat.
type HeartbeatOption func(*Heartbeat)

// WithHealth makes every ping consult fn (e.g. selfhealth.Tracker.Status):
// when unhealthy the heartbeat POSTs the reason to "<url>/fail"
// (Healthchecks.io convention) instead of the normal ping, so the external
// check goes red even though the process is alive.
func WithHealth(fn func() (healthy bool, reason string)) HeartbeatOption {
	return func(h *Heartbeat) { h.health = fn }
}

// WithMask sets the masking applied to the /fail reason before it leaves the
// host (e.g. the AI masker plus bot-token redaction). The reason is also
// truncated to maxFailBodyBytes.
func WithMask(fn func(string) string) HeartbeatOption {
	return func(h *Heartbeat) {
		if fn != nil {
			h.mask = fn
		}
	}
}

// NewHeartbeat builds a heartbeat. interval <= 0 defaults to 1m. hc may be nil.
func NewHeartbeat(pingURL string, interval time.Duration, hc *http.Client, logger *slog.Logger, opts ...HeartbeatOption) *Heartbeat {
	if interval <= 0 {
		interval = time.Minute
	}
	if hc == nil {
		hc = &http.Client{}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	h := &Heartbeat{
		url:      pingURL,
		interval: interval,
		timeout:  min(10*time.Second, interval),
		hc:       hc,
		log:      logger,
		mask:     func(s string) string { return s },
	}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Run pings immediately and then every interval until ctx is done. With an
// empty URL it returns immediately. Ping failures are logged (without URL)
// and never stop the loop.
func (h *Heartbeat) Run(ctx context.Context) error {
	if h.url == "" {
		return nil
	}
	t := time.NewTicker(h.interval)
	defer t.Stop()
	for {
		if err := h.Ping(ctx); err != nil && ctx.Err() == nil {
			h.log.Warn("heartbeat ping failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Ping sends one GET with a timeout, or, when the health function reports
// unhealthy, one POST to "<url>/fail" whose body is the masked, truncated
// reason. Returned errors never contain the URL.
func (h *Heartbeat) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	method, target, body := http.MethodGet, h.url, ""
	if h.health != nil {
		if ok, reason := h.health(); !ok {
			fail, err := failURL(h.url)
			if err != nil {
				return errors.New("heartbeat: invalid url")
			}
			method, target = http.MethodPost, fail
			body = textutil.TruncateBytes(stripURL(h.mask(reason), h.url), maxFailBodyBytes)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	if err != nil {
		return errors.New("heartbeat: invalid url")
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	resp, err := h.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return &sanitizedError{msg: "heartbeat: request: " + stripURL(stripURL(err.Error(), target), h.url), err: err}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("heartbeat: unexpected status %d", resp.StatusCode)
	}
	return nil
}

// failURL appends "/fail" to the ping URL's path, keeping any query.
func failURL(ping string) (string, error) {
	u, err := url.Parse(ping)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/fail"
	u.RawPath = ""
	return u.String(), nil
}

// RedactSecret replaces every occurrence of secret in s (no-op for an empty
// secret), e.g. the bot token in a self-health reason.
func RedactSecret(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[REDACTED]")
}

func stripURL(s, u string) string {
	if u == "" {
		return s
	}
	return strings.ReplaceAll(s, u, "[URL]")
}
