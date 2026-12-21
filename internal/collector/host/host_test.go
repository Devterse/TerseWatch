package host

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

type fakeSource struct {
	cpu     cpuTimes
	netS    netStats
	boot    time.Time
	diskErr error
}

func (f *fakeSource) cpuTimes(context.Context) (cpuTimes, error) { return f.cpu, nil }
func (f *fakeSource) load1(context.Context) (float64, error)     { return 0.5, nil }
func (f *fakeSource) memory(context.Context) (memStats, error) {
	return memStats{usedPercent: 40, used: 4 << 30}, nil
}
func (f *fakeSource) swapPercent(context.Context) (float64, error) { return 1, nil }
func (f *fakeSource) disk(_ context.Context, p string) (diskStats, error) {
	if f.diskErr != nil && p == "/bad" {
		return diskStats{}, f.diskErr
	}
	return diskStats{usedPercent: 70, free: 10 << 30}, nil
}
func (f *fakeSource) net(context.Context) (netStats, error)       { return f.netS, nil }
func (f *fakeSource) bootTime(context.Context) (time.Time, error) { return f.boot, nil }

func metric(res domain.CollectResult, name string) (domain.Metric, bool) {
	for _, m := range res.Metrics {
		if m.Name == name {
			return m, true
		}
	}
	return domain.Metric{}, false
}

func TestCollectRatesAndRestart(t *testing.T) {
	boot := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	src := &fakeSource{cpu: cpuTimes{busy: 100, total: 1000}, netS: netStats{rx: 1000, tx: 500}, boot: boot}
	c := newCollector("web-1", []string{"/", "/data"}, src)
	clock := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return clock }

	res, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := metric(res, "cpu.percent"); ok {
		t.Fatal("cpu.percent needs two samples")
	}
	if _, ok := metric(res, "net.rx_bytes_per_sec"); ok {
		t.Fatal("net rate needs two samples")
	}
	if len(res.Changes) != 0 {
		t.Fatal("first collect must not emit changes")
	}
	var disks int
	for _, m := range res.Metrics {
		if m.Name == "disk.used_percent" {
			disks++
			if m.Labels["path"] == "" {
				t.Fatal("disk metric without path label")
			}
		}
		if m.Target != "web-1" {
			t.Fatalf("metric target %q", m.Target)
		}
	}
	if disks != 2 {
		t.Fatalf("disk metrics = %d", disks)
	}

	clock = clock.Add(10 * time.Second)
	src.cpu = cpuTimes{busy: 150, total: 1200} // 50/200 = 25%
	src.netS = netStats{rx: 11000, tx: 2500}
	src.boot = boot.Add(time.Second) // jitter, not a reboot
	res, err = c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := metric(res, "cpu.percent"); m.Value != 25 {
		t.Fatalf("cpu.percent = %v", m.Value)
	}
	if m, _ := metric(res, "net.rx_bytes_per_sec"); m.Value != 1000 {
		t.Fatalf("rx rate = %v", m.Value)
	}
	if m, _ := metric(res, "net.tx_bytes_per_sec"); m.Value != 200 {
		t.Fatalf("tx rate = %v", m.Value)
	}
	if len(res.Changes) != 0 {
		t.Fatal("boot time jitter must not be a restart")
	}

	clock = clock.Add(10 * time.Second)
	src.boot = boot.Add(48 * time.Hour)
	src.netS = netStats{rx: 10, tx: 10} // counter reset
	res, _ = c.Collect(context.Background())
	if len(res.Changes) != 1 || res.Changes[0].Kind != domain.ChangeProcessRestart || res.Changes[0].Target != "web-1" {
		t.Fatalf("want one process_restart, got %+v", res.Changes)
	}
	if _, ok := metric(res, "net.rx_bytes_per_sec"); ok {
		t.Fatal("counter reset must skip the rate sample")
	}
}

func TestCollectPartialError(t *testing.T) {
	src := &fakeSource{diskErr: errors.New("eperm")}
	c := newCollector("web-1", []string{"/", "/bad"}, src)
	res, err := c.Collect(context.Background())
	if err == nil {
		t.Fatal("expected error for failing disk path")
	}
	if _, ok := metric(res, "mem.used_percent"); !ok {
		t.Fatal("other metrics must still be returned")
	}
}

func TestNewAndRealHost(t *testing.T) {
	ts, err := New(config.Target{Name: "local", Type: config.TypeHost}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ts.Collectors) != 1 || ts.Collectors[0].Interval != 15*time.Second {
		t.Fatalf("unexpected target set %+v", ts)
	}
	c := ts.Collectors[0].Collector
	if c.Name() != "host:local:metrics" {
		t.Fatalf("name %q", c.Name())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Collect(ctx); err != nil {
		t.Logf("first collect (partial errors tolerated): %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	res, _ := c.Collect(ctx)
	m, ok := metric(res, "mem.used_percent")
	if !ok || m.Value <= 0 || m.Value > 100 {
		t.Fatalf("mem.used_percent = %+v", m)
	}
	if d, ok := metric(res, "disk.used_percent"); !ok || d.Labels["path"] != "/" {
		t.Fatalf("disk metric missing: %+v", d)
	}
	if cp, ok := metric(res, "cpu.percent"); ok && (cp.Value < 0 || cp.Value > 100) {
		t.Fatalf("cpu.percent out of range: %v", cp.Value)
	}
	if _, err := New(config.Target{}, config.Intervals{}); err == nil {
		t.Fatal("empty name should fail")
	}
}

func TestRecentBootOnFirstCollect(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	boot := now.Add(-3 * time.Minute)
	c := newCollector("web-1", []string{"/"}, &fakeSource{boot: boot})
	c.now = func() time.Time { return now }
	res, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 1 {
		t.Fatalf("want host_reboot on first collect after a recent boot, got %+v", res.Changes)
	}
	ch := res.Changes[0]
	if ch.Kind != domain.ChangeProcessRestart || ch.Target != "web-1" || ch.Detail["what"] != "host_reboot" || !ch.At.Equal(boot) {
		t.Fatalf("bad event %+v", ch)
	}
	// Not repeated on the next collect.
	res, _ = c.Collect(context.Background())
	if len(res.Changes) != 0 {
		t.Fatalf("repeated: %+v", res.Changes)
	}

	// Boot older than the window: nothing.
	old := newCollector("web-2", []string{"/"}, &fakeSource{boot: now.Add(-RecentBootWindow - time.Second)})
	old.now = func() time.Time { return now }
	if res, _ := old.Collect(context.Background()); len(res.Changes) != 0 {
		t.Fatalf("old boot must not emit: %+v", res.Changes)
	}
	// Configurable window.
	custom := newCollector("web-3", []string{"/"}, &fakeSource{boot: now.Add(-20 * time.Minute)})
	custom.now = func() time.Time { return now }
	custom.recentBoot = 30 * time.Minute
	if res, _ := custom.Collect(context.Background()); len(res.Changes) != 1 {
		t.Fatalf("custom window: %+v", res.Changes)
	}
}
