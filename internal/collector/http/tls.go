package httpcollector

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// certEmitEvery is the minimum interval between two
// domain.MetricTLSCertDaysLeft points of one host: the value changes only
// on renewal (which is emitted at once, see certEmitter), so writing it on
// every 10s liveness tick would only add rows.
const certEmitEvery = 5 * time.Minute

// fetched is the outcome of one bounded GET: status, at most limit body bytes
// and the TLS handshake state of every https hop of the redirect chain.
type fetched struct {
	status int
	body   []byte
	hops   []tlsHop // first request first; one per distinct host label
}

// tlsHop is the TLS state of one response of a redirect chain.
type tlsHop struct {
	host  string // hostLabel of the request URL
	state *tls.ConnectionState
}

// newFetched records the TLS state of the final response and of every
// redirect response before it (resp.Request.Response chain): an apex
// certificate that only redirects to www still expires. No extra request is
// made. Hops are deduplicated by host label, the first occurrence wins.
func newFetched(resp *http.Response, body []byte) fetched {
	f := fetched{status: resp.StatusCode, body: body}
	// Walk from the final response back to the first one; the TLS state is
	// read while walking (the earlier responses' bodies are already closed
	// by the client).
	var rev []tlsHop
	for r, n := resp, 0; r != nil && n <= maxRedirects; n++ {
		req := r.Request
		if r.TLS != nil && req != nil && req.URL != nil {
			if h := hostLabel(req.URL); h != "" {
				rev = append(rev, tlsHop{host: h, state: r.TLS})
			}
		}
		if req == nil {
			break
		}
		r = req.Response
	}
	seen := map[string]bool{}
	for i := len(rev) - 1; i >= 0; i-- {
		if !seen[rev[i].host] {
			seen[rev[i].host] = true
			f.hops = append(f.hops, rev[i])
		}
	}
	return f
}

// hostLabel is the "host" label of a certificate series: the lower-cased
// hostname, plus ":port" when the port is not the https default (two ports
// of one host may serve different certificates).
func hostLabel(u *url.URL) string {
	h := strings.ToLower(u.Hostname())
	if h == "" {
		return ""
	}
	if p := u.Port(); p != "" && p != "443" {
		return net.JoinHostPort(h, p)
	}
	return h
}

// earliestNotAfter returns the earliest NotAfter of the certificates the
// connection depends on, excluding the trust anchor:
//   - verifying targets: the first verified chain (leaf ... root) minus its
//     last element, the root from the local trust store. Extra certificates
//     the server sends but the client did not use (a cross-signed root, an
//     unneeded intermediate) do not count.
//   - insecure_skip_tls targets (no verified chain): the leaf and every
//     certificate sent after it, except a self-signed one (a root the server
//     bundles needlessly).
//
// Intermediates are included because an expired intermediate breaks
// verification exactly like an expired leaf.
func earliestNotAfter(cs *tls.ConnectionState) (time.Time, bool) {
	if cs == nil {
		return time.Time{}, false
	}
	var earliest time.Time
	found := false
	consider := func(c *x509.Certificate) {
		if c != nil && (!found || c.NotAfter.Before(earliest)) {
			earliest, found = c.NotAfter, true
		}
	}
	if len(cs.VerifiedChains) > 0 && len(cs.VerifiedChains[0]) > 0 {
		chain := cs.VerifiedChains[0]
		if len(chain) > 1 {
			chain = chain[:len(chain)-1]
		}
		for _, c := range chain {
			consider(c)
		}
		return earliest, found
	}
	for i, c := range cs.PeerCertificates {
		if c == nil || (i > 0 && selfSigned(c)) {
			continue
		}
		consider(c)
	}
	return earliest, found
}

func selfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawSubject, c.RawIssuer) && c.CheckSignatureFrom(c) == nil
}

func certMetric(target, host string, notAfter, now time.Time) domain.Metric {
	return domain.Metric{
		Target: target,
		Name:   domain.MetricTLSCertDaysLeft,
		Value:  notAfter.Sub(now).Hours() / 24,
		Unit:   "days",
		Labels: map[string]string{"host": host},
		At:     now,
	}
}

// certEmitter throttles the certificate metric of one collector to one
// point per host every certEmitEvery. A host seen for the first time, or
// whose certificate changed (renewal), is emitted at once, so a `for: 0s`
// rule fires on the first probe and resolves on the first probe after
// renewal. State is bounded: entries older than certEmitEvery are dropped
// (they would be emitted again anyway).
type certEmitter struct {
	mu   sync.Mutex
	last map[string]certEmit // host label -> last emitted
}

type certEmit struct {
	at       time.Time
	notAfter time.Time
}

// metrics returns the certificate metrics of f that are due at now.
func (c *certEmitter) metrics(target string, f fetched, now time.Time) []domain.Metric {
	c.mu.Lock()
	defer c.mu.Unlock()
	for h, e := range c.last {
		if now.Sub(e.at) >= certEmitEvery || now.Before(e.at) {
			delete(c.last, h)
		}
	}
	var out []domain.Metric
	for _, h := range f.hops {
		notAfter, ok := earliestNotAfter(h.state)
		if !ok {
			continue
		}
		if e, ok := c.last[h.host]; ok && e.notAfter.Equal(notAfter) {
			continue
		}
		if c.last == nil {
			c.last = map[string]certEmit{}
		}
		c.last[h.host] = certEmit{at: now, notAfter: notAfter}
		out = append(out, certMetric(target, h.host, notAfter, now))
	}
	return out
}
