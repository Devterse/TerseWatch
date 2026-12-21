//go:build integration

package httpcollector

import (
	"context"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Devterse/TerseWatch/internal/config"
)

// TestProbeAgainstNginx runs the liveness probe against a real nginx, then
// stops the container and checks the probe reports Up=false within the
// timeout instead of hanging.
func TestProbeAgainstNginx(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	ctr, err := testcontainers.Run(ctx, "nginx:1.27-alpine",
		testcontainers.WithExposedPorts("80/tcp"),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/").WithPort("80/tcp").WithStartupTimeout(time.Minute)),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start nginx: %v", err)
	}
	endpoint, err := ctr.PortEndpoint(ctx, "80/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}

	ts, err := New(config.Target{Name: "nginx", Type: config.TypeHTTP, HTTP: &config.HTTPTarget{URL: endpoint + "/"}}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	probe := ts.Collectors[0].Collector

	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	res, err := probe.Collect(cctx)
	ccancel()
	if err != nil || res.Up == nil || !*res.Up {
		t.Fatalf("nginx should be up: %v %+v", err, res)
	}
	if m, ok := metric(res, "http.status"); !ok || m.Value != 200 {
		t.Fatalf("status %+v", m)
	}

	// 404 path => down without error.
	ts404, _ := New(config.Target{Name: "nginx404", HTTP: &config.HTTPTarget{URL: endpoint + "/missing"}}, config.Intervals{})
	cctx, ccancel = context.WithTimeout(ctx, 5*time.Second)
	res, err = ts404.Collectors[0].Collector.Collect(cctx)
	ccancel()
	if err != nil || res.Up == nil || *res.Up {
		t.Fatalf("404 should be Up=false without error: %v %+v", err, res)
	}

	stopTimeout := 5 * time.Second
	if err := ctr.Stop(ctx, &stopTimeout); err != nil {
		t.Fatal(err)
	}
	cctx, ccancel = context.WithTimeout(ctx, 3*time.Second)
	start := time.Now()
	res, err = probe.Collect(cctx)
	ccancel()
	if err == nil || res.Up == nil || *res.Up {
		t.Fatalf("stopped nginx should be down with error: %v %+v", err, res)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("probe did not respect the context timeout")
	}
}
