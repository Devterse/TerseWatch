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

// testCert is a generated certificate with its key.
type testCert struct {
	cert *x509.Certificate
	der  []byte
	key  *ecdsa.PrivateKey
}

// newTestCert creates a certificate valid until notAfter, signed by parent
// (self-signed when parent is nil). isCA makes it usable as an issuer.
func newTestCert(t *testing.T, cn string, notAfter time.Time, isCA bool, parent *testCert) testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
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
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  isCA,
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

// tlsServer serves 200 (and a minimal actuator) over TLS presenting chain
// (leaf first, then whatever else the server sends).
func tlsServer(t *testing.T, chain ...testCert) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/health") {
			_, _ = w.Write([]byte(`{"status":"UP"}`))
			return
		}
		if strings.Contains(r.URL.Path, "/metrics/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	var raw [][]byte
	for _, c := range chain {
		raw = append(raw, c.der)
	}
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: raw, PrivateKey: chain[0].key, Leaf: chain[0].cert}}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func insecureTarget(url string) config.Target {
	return config.Target{Name: "web", Type: config.TypeHTTP, HTTP: &config.HTTPTarget{URL: url, InsecureSkipTLS: true}}
}

func certDays(t *testing.T, res domain.CollectResult) (domain.Metric, bool) {
	t.Helper()
	var found []domain.Metric
	for _, m := range res.Metrics {
		if m.Name == domain.MetricTLSCertDaysLeft {
			found = append(found, m)
		}
	}
	if len(found) > 1 {
		t.Fatalf("%d cert metrics in one result", len(found))
	}
	if len(found) == 0 {
		return domain.Metric{}, false
	}
	return found[0], true
}

// The probe reports the days left of the served certificate as float days
// (negative once expired), labelled with host:port (non-443 port), for an
// insecure_skip_tls target too, from its single GET.
func TestProbeTLSCertDaysLeft(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		left time.Duration
	}{
		{"expired", -3 * 24 * time.Hour},
		{"5 days", 5 * 24 * time.Hour},
		{"90 days", 90 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaf := newTestCert(t, "leaf", now.Add(tc.left), false, nil)
			var requests atomic.Int32
			srv := tlsServer(t, leaf)
			inner := srv.Config.Handler
			srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); inner.ServeHTTP(w, r) })

			ts, err := New(insecureTarget(srv.URL+"/ping"), config.Intervals{})
			if err != nil {
				t.Fatal(err)
			}
			defer ts.Close()
			res, err := ts.Collectors[0].Collector.Collect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			m, ok := certDays(t, res)
			if !ok {
				t.Fatalf("no %s metric: %+v", domain.MetricTLSCertDaysLeft, res.Metrics)
			}
			want := tc.left.Hours() / 24
			if math.Abs(m.Value-want) > 0.01 {
				t.Errorf("days left = %v, want ~%v", m.Value, want)
			}
			// Non-default port: the label carries it (see hostLabel).
			if m.Labels["host"] != strings.TrimPrefix(srv.URL, "https://") || len(m.Labels) != 1 || m.Unit != "days" || m.Target != "web" {
				t.Errorf("metric = %+v", m)
			}
			if n := requests.Load(); n != 1 {
				t.Errorf("requests = %d, want 1 (no extra request)", n)
			}
		})
	}
}

// The earliest NotAfter of the served leaf and intermediates wins; a root
// the server bundles (self-signed, after the leaf) is ignored.
func TestEarliestNotAfterChain(t *testing.T) {
	now := time.Now()
	root := newTestCert(t, "root", now.Add(2*24*time.Hour), true, nil) // earliest, but a bundled root
	inter := newTestCert(t, "inter", now.Add(10*24*time.Hour), true, &root)
	leaf := newTestCert(t, "leaf", now.Add(60*24*time.Hour), false, &inter)

	got, ok := earliestNotAfter(&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf.cert, inter.cert, root.cert}})
	if !ok || !got.Equal(inter.cert.NotAfter) {
		t.Fatalf("earliest = %v %v, want intermediate %v", got, ok, inter.cert.NotAfter)
	}
	// Over a verified connection too (root trusted, not insecure).
	srv := tlsServer(t, leaf, inter, root)
	pool := x509.NewCertPool()
	pool.AddCert(root.cert)
	c := newClient(false)
	c.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	p := &Probe{target: "web", url: srv.URL, expect: http.StatusOK, client: c, now: time.Now}
	res, err := p.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m, ok := certDays(t, res)
	if !ok || math.Abs(m.Value-10) > 0.01 {
		t.Fatalf("days left = %+v %v, want ~10 (intermediate)", m, ok)
	}

	if _, ok := earliestNotAfter(nil); ok {
		t.Error("nil state reports a certificate")
	}
	if _, ok := earliestNotAfter(&tls.ConnectionState{}); ok {
		t.Error("empty chain reports a certificate")
	}
}

// Plain http and a request that fails before TLS completes emit nothing.
func TestProbeTLSCertNothingWithoutTLS(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer plain.Close()
	ts, err := New(insecureTarget(plain.URL), config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	res, err := ts.Collectors[0].Collector.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := certDays(t, res); ok {
		t.Error("plain http reported a certificate")
	}

	// Handshake fails: an expired certificate on a verifying (non-insecure)
	// target, and a closed port.
	leaf := newTestCert(t, "leaf", time.Now().Add(-24*time.Hour), false, nil)
	srv := tlsServer(t, leaf)
	closed := tlsServer(t, leaf)
	closedURL := closed.URL
	closed.Close()
	for _, u := range []string{srv.URL, closedURL} {
		ts, err := New(config.Target{Name: "web", Type: config.TypeHTTP, HTTP: &config.HTTPTarget{URL: u}}, config.Intervals{})
		if err != nil {
			t.Fatal(err)
		}
		res, err := ts.Collectors[0].Collector.Collect(context.Background())
		_ = ts.Close()
		if err == nil {
			t.Fatalf("%s: want error", u)
		}
		if _, ok := certDays(t, res); ok {
			t.Errorf("%s: failed request reported a certificate", u)
		}
		if res.Up == nil || *res.Up {
			t.Errorf("%s: want down", u)
		}
	}
}

// The actuator reports the certificate only when it is served by another
// host:port than the https liveness URL, so the two never write the same
// series twice.
func TestActuatorTLSCertOtherHostOnly(t *testing.T) {
	leaf := newTestCert(t, "leaf", time.Now().Add(20*24*time.Hour), false, nil)
	srv := tlsServer(t, leaf)
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]

	for _, tc := range []struct {
		name, url, actuator string
		want                bool
	}{
		{"same host", srv.URL + "/ping", srv.URL + "/actuator", false},
		{"other host", "https://127.0.0.1" + port + "/ping", "https://localhost" + port + "/actuator", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tgt := insecureTarget(tc.url)
			tgt.HTTP.ActuatorBase = tc.actuator
			ts, err := New(tgt, config.Intervals{})
			if err != nil {
				t.Fatal(err)
			}
			defer ts.Close()
			if len(ts.Collectors) != 2 {
				t.Fatalf("collectors = %d", len(ts.Collectors))
			}
			res, err := ts.Collectors[1].Collector.Collect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			m, ok := certDays(t, res)
			if ok != tc.want {
				t.Fatalf("actuator cert metric = %v, want %v (%+v)", ok, tc.want, res.Metrics)
			}
			if ok && (m.Labels["host"] != "localhost"+port || math.Abs(m.Value-20) > 0.01) {
				t.Errorf("metric = %+v", m)
			}
		})
	}
}
