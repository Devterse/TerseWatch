package httpcollector

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// certsByHost returns the certificate metrics of res keyed by host label,
// failing on a duplicate host.
func certsByHost(t *testing.T, res domain.CollectResult) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, m := range res.Metrics {
		if m.Name != domain.MetricTLSCertDaysLeft {
			continue
		}
		h := m.Labels["host"]
		if _, dup := out[h]; dup {
			t.Fatalf("host %s reported twice: %+v", h, res.Metrics)
		}
		out[h] = m.Value
	}
	return out
}

func hostOf(srvURL string) string { return strings.TrimPrefix(srvURL, "https://") }

// Every https hop of a redirect chain is measured from the responses the
// client already received: apex (3 days, redirects) -> www (80 days) gives
// two series, still one request per server. A redirect within one host gives
// one series.
func TestProbeTLSCertEveryRedirectHop(t *testing.T) {
	now := time.Now()
	final := tlsServer(t, newTestCert(t, "www", now.Add(80*24*time.Hour), false, nil))
	var apexReqs, finalReqs atomic.Int32
	finalInner := final.Config.Handler
	final.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finalReqs.Add(1)
		finalInner.ServeHTTP(w, r)
	})
	apex := tlsServer(t, newTestCert(t, "apex", now.Add(3*24*time.Hour), false, nil))
	apex.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apexReqs.Add(1)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/next", http.StatusFound) // same host first
			return
		}
		// Another host (localhost instead of 127.0.0.1, another port).
		http.Redirect(w, r, "https://localhost"+final.URL[strings.LastIndex(final.URL, ":"):]+"/ping", http.StatusMovedPermanently)
	})

	ts, err := New(insecureTarget(apex.URL+"/start"), config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	res, err := ts.Collectors[0].Collector.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := certsByHost(t, res)
	finalHost := "localhost" + final.URL[strings.LastIndex(final.URL, ":"):]
	if len(got) != 2 || math.Abs(got[hostOf(apex.URL)]-3) > 0.01 || math.Abs(got[finalHost]-80) > 0.01 {
		t.Fatalf("cert metrics = %v, want %s≈3 and %s≈80", got, hostOf(apex.URL), finalHost)
	}
	if apexReqs.Load() != 2 || finalReqs.Load() != 1 {
		t.Errorf("requests apex=%d final=%d, want 2 and 1 (no extra request)", apexReqs.Load(), finalReqs.Load())
	}
}

// The certificate point of a host is written at most every certEmitEvery,
// except the first sighting and a changed certificate (renewal), which are
// written at once.
func TestProbeTLSCertEmitThrottle(t *testing.T) {
	start := time.Now()
	old := newTestCert(t, "leaf", start.Add(5*24*time.Hour), false, nil)
	renewed := newTestCert(t, "leaf", start.Add(90*24*time.Hour), false, nil)
	var cur atomic.Pointer[tls.Certificate]
	set := func(c testCert) {
		cur.Store(&tls.Certificate{Certificate: [][]byte{c.der}, PrivateKey: c.key, Leaf: c.cert})
	}
	set(old)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	// GetConfigForClient (not GetCertificate: without SNI the server would
	// fall back to httptest's own certificate).
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return &tls.Config{Certificates: []tls.Certificate{*cur.Load()}, MinVersion: tls.VersionTLS12}, nil
	}}
	srv.StartTLS()
	defer srv.Close()

	clock := start
	c := newClient(true)
	defer c.CloseIdleConnections()
	p := &Probe{target: "web", url: srv.URL, expect: http.StatusOK, client: c, now: func() time.Time { return clock }}
	collect := func(at time.Duration) map[string]float64 {
		t.Helper()
		clock = start.Add(at)
		res, err := p.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return certsByHost(t, res)
	}
	host := hostOf(srv.URL)
	if got := collect(0); len(got) != 1 || math.Abs(got[host]-5) > 0.01 {
		t.Fatalf("first probe: %v, want one point", got)
	}
	for _, at := range []time.Duration{10 * time.Second, time.Minute, 4*time.Minute + 59*time.Second} {
		if got := collect(at); len(got) != 0 {
			t.Fatalf("at %v: %v, want no point (throttled)", at, got)
		}
	}
	if got := collect(5 * time.Minute); len(got) != 1 {
		t.Fatalf("at 5m: %v, want a point", got)
	}
	// Renewal (seen on the next connection) is written at once.
	set(renewed)
	c.CloseIdleConnections()
	got := collect(5*time.Minute + 10*time.Second)
	if v, ok := got[host]; !ok || math.Abs(v-(90-(5*time.Minute+10*time.Second).Hours()/24)) > 0.01 {
		t.Fatalf("after renewal: %v, want the renewed certificate at once", got)
	}
	if got := collect(6 * time.Minute); len(got) != 0 {
		t.Fatalf("after renewal: %v, want throttled again", got)
	}
}

// actuator_base over https is measured unless the https liveness URL reaches
// the same host and port; a plain-http URL measures nothing itself.
func TestActuatorReportsTLS(t *testing.T) {
	for _, tc := range []struct {
		url, actuator string
		want          bool
	}{
		{"http://app:8080/health", "https://app:8443/actuator", true},   // plain url, same host
		{"http://app/health", "https://app/actuator", true},             // plain url, same host and port 443
		{"https://app/health", "https://app:8443/actuator", true},       // other port
		{"https://app/health", "https://APP:443/actuator", false},       // same host:port
		{"https://app:8443/health", "https://app:8443/actuator", false}, // same host:port
		{"https://app/health", "https://other/actuator", true},          // other host
		{"https://app/health", "http://app:8080/actuator", false},       // plain actuator
	} {
		if got := actuatorReportsTLS(tc.url, tc.actuator); got != tc.want {
			t.Errorf("actuatorReportsTLS(%s, %s) = %v, want %v", tc.url, tc.actuator, got, tc.want)
		}
	}

	// End to end: plain-http liveness URL, https actuator on the same host.
	leaf := newTestCert(t, "leaf", time.Now().Add(5*24*time.Hour), false, nil)
	act := tlsServer(t, leaf)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer plain.Close()
	tgt := insecureTarget(plain.URL + "/ping")
	tgt.HTTP.ActuatorBase = act.URL + "/actuator"
	ts, err := New(tgt, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	res, err := ts.Collectors[1].Collector.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := certsByHost(t, res); len(got) != 1 || math.Abs(got[hostOf(act.URL)]-5) > 0.01 {
		t.Fatalf("actuator cert metrics = %v, want %s≈5", got, hostOf(act.URL))
	}
}

// newCertWithKey is newTestCert with a given subject key (to cross-sign a
// root) and issuer.
func newCertWithKey(t *testing.T, cn string, notAfter time.Time, key *ecdsa.PrivateKey, parent *testCert) testCert {
	t.Helper()
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-365 * 24 * time.Hour),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
	}
	issuer, signer := tmpl, key
	if parent != nil {
		issuer, signer = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCert{cert: c, der: der, key: key}
}

// A verifying target uses the verified chain minus its trust anchor: a
// cross-signed copy of the root that the server still sends (expiring in 2
// days, signed by an old CA) is not counted, because the client built its
// path to the trusted root. An insecure target has no verified chain and
// falls back to every served certificate except self-signed ones.
func TestEarliestNotAfterVerifiedChain(t *testing.T) {
	now := time.Now()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := newCertWithKey(t, "root", now.Add(3650*24*time.Hour), rootKey, nil)
	oldCA := newTestCert(t, "old-ca", now.Add(2*24*time.Hour), true, nil)
	crossRoot := newCertWithKey(t, "root", now.Add(2*24*time.Hour), rootKey, &oldCA) // same subject+key, cross-signed
	inter := newTestCert(t, "inter", now.Add(30*24*time.Hour), true, &root)
	leaf := newTestCert(t, "leaf", now.Add(60*24*time.Hour), false, &inter)

	srv := tlsServer(t, leaf, inter, crossRoot)
	pool := x509.NewCertPool()
	pool.AddCert(root.cert)
	c := newClient(false)
	c.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	defer c.CloseIdleConnections()
	p := &Probe{target: "web", url: srv.URL, expect: http.StatusOK, client: c, now: time.Now}
	res, err := p.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := certsByHost(t, res); math.Abs(got[hostOf(srv.URL)]-30) > 0.01 {
		t.Fatalf("verifying target: %v, want ≈30 (intermediate; cross-signed root ignored)", got)
	}

	// Insecure: PeerCertificates fallback (the cross-signed cert counts).
	ip := &Probe{target: "web", url: srv.URL, expect: http.StatusOK, client: newClient(true), now: time.Now}
	defer ip.client.CloseIdleConnections()
	res, err = ip.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := certsByHost(t, res); math.Abs(got[hostOf(srv.URL)]-2) > 0.01 {
		t.Fatalf("insecure target: %v, want ≈2 (served chain)", got)
	}

	// A verified chain of one (a trusted self-signed leaf) uses that leaf.
	self := newTestCert(t, "self", now.Add(7*24*time.Hour), false, nil)
	got, ok := earliestNotAfter(&tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{self.cert}}})
	if !ok || !got.Equal(self.cert.NotAfter) {
		t.Fatalf("single verified chain = %v %v", got, ok)
	}
}
