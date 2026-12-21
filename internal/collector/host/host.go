// Package host collects local host metrics (CPU, load, memory, swap, disk,
// network) with gopsutil and emits a process_restart change event when the
// host boot time changes.
package host

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	gohost "github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"

	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// bootTolerance absorbs the boot-time jitter some platforms show (boot time
// is derived from uptime and can move by a second between reads).
const bootTolerance = 60 * time.Second

// RecentBootWindow: TerseWatch normally restarts together with the host, so
// a reboot is usually only visible on the first collect. If the host booted
// less than this long before the first collect, a process_restart
// (what=host_reboot) is emitted.
const RecentBootWindow = 15 * time.Minute

// cpuTimes is the subset of cpu.TimesStat we need.
type cpuTimes struct{ busy, total float64 }

type memStats struct {
	usedPercent float64
	used        uint64
}

type diskStats struct {
	usedPercent float64
	free        uint64
}

type netStats struct{ rx, tx uint64 }

// source abstracts gopsutil so tests can inject values.
type source interface {
	cpuTimes(ctx context.Context) (cpuTimes, error)
	load1(ctx context.Context) (float64, error)
	memory(ctx context.Context) (memStats, error)
	swapPercent(ctx context.Context) (float64, error)
	disk(ctx context.Context, path string) (diskStats, error)
	net(ctx context.Context) (netStats, error)
	bootTime(ctx context.Context) (time.Time, error)
}

// Collector is the host metrics-tier collector.
type Collector struct {
	target    string
	diskPaths []string
	src       source
	now       func() time.Time
	// recentBoot is the first-collect reboot window (RecentBootWindow).
	recentBoot time.Duration

	// previous sample, kept on the instance (called sequentially).
	prevCPU  *cpuTimes
	prevNet  *netStats
	prevNetT time.Time
	prevBoot time.Time
}

// New builds the TargetSet of a host target (one metrics-tier collector).
func New(t config.Target, iv config.Intervals) (domain.TargetSet, error) {
	if t.Name == "" {
		return domain.TargetSet{}, errors.New("host: target name is required")
	}
	paths := []string{"/"}
	if t.Host != nil && len(t.Host.DiskPaths) > 0 {
		paths = append([]string(nil), t.Host.DiskPaths...)
	}
	c := newCollector(t.Name, paths, gopsutilSource{})
	return domain.TargetSet{
		Target:     t.Name,
		Collectors: []domain.ScheduledCollector{collector.Entry(c, t.Name, domain.TierMetrics, iv)},
	}, nil
}

func newCollector(target string, paths []string, src source) *Collector {
	return &Collector{target: target, diskPaths: paths, src: src, now: time.Now, recentBoot: RecentBootWindow}
}

// Name implements domain.Collector.
func (c *Collector) Name() string { return "host:" + c.target + ":metrics" }

// Collect samples the host. Individual source failures are joined into the
// returned error while the remaining metrics are still returned.
func (c *Collector) Collect(ctx context.Context) (domain.CollectResult, error) {
	now := c.now()
	res := domain.CollectResult{Target: c.target, Tier: domain.TierMetrics, At: now}
	var errs []error
	add := func(name string, v float64, unit string, labels map[string]string) {
		res.Metrics = append(res.Metrics, domain.Metric{Target: c.target, Name: name, Value: v, Unit: unit, Labels: labels, At: now})
	}

	if ct, err := c.src.cpuTimes(ctx); err != nil {
		errs = append(errs, fmt.Errorf("cpu: %w", err))
	} else {
		if p := c.prevCPU; p != nil {
			dTotal, dBusy := ct.total-p.total, ct.busy-p.busy
			if dTotal > 0 && dBusy >= 0 {
				add("cpu.percent", clamp(dBusy/dTotal*100, 0, 100), "%", nil)
			}
		}
		c.prevCPU = &ct
	}

	if l, err := c.src.load1(ctx); err != nil {
		errs = append(errs, fmt.Errorf("load: %w", err))
	} else {
		add("load.1", l, "", nil)
	}

	if m, err := c.src.memory(ctx); err != nil {
		errs = append(errs, fmt.Errorf("memory: %w", err))
	} else {
		add("mem.used_percent", m.usedPercent, "%", nil)
		add("mem.used_bytes", float64(m.used), "bytes", nil)
	}

	if s, err := c.src.swapPercent(ctx); err != nil {
		errs = append(errs, fmt.Errorf("swap: %w", err))
	} else {
		add("swap.used_percent", s, "%", nil)
	}

	for _, p := range c.diskPaths {
		d, err := c.src.disk(ctx, p)
		if err != nil {
			errs = append(errs, fmt.Errorf("disk %s: %w", p, err))
			continue
		}
		add("disk.used_percent", d.usedPercent, "%", map[string]string{"path": p})
		add("disk.free_bytes", float64(d.free), "bytes", map[string]string{"path": p})
	}

	if n, err := c.src.net(ctx); err != nil {
		errs = append(errs, fmt.Errorf("net: %w", err))
	} else {
		if p := c.prevNet; p != nil {
			secs := now.Sub(c.prevNetT).Seconds()
			if secs > 0 && n.rx >= p.rx && n.tx >= p.tx { // counter reset => skip one sample
				add("net.rx_bytes_per_sec", float64(n.rx-p.rx)/secs, "bytes/s", nil)
				add("net.tx_bytes_per_sec", float64(n.tx-p.tx)/secs, "bytes/s", nil)
			}
		}
		c.prevNet, c.prevNetT = &n, now
	}

	if bt, err := c.src.bootTime(ctx); err != nil {
		errs = append(errs, fmt.Errorf("boot time: %w", err))
	} else {
		switch {
		case c.prevBoot.IsZero():
			// First collect: report a reboot only if it was recent.
			if since := now.Sub(bt); since >= 0 && since < c.recentBoot {
				res.Changes = append(res.Changes, domain.ChangeEvent{
					Target: c.target,
					Kind:   domain.ChangeProcessRestart,
					At:     bt,
					Detail: map[string]string{
						"what":          "host_reboot",
						"new_boot_time": bt.UTC().Format(time.RFC3339),
						"detected":      "recent_boot_at_start",
					},
				})
			}
		case absDur(bt.Sub(c.prevBoot)) > bootTolerance:
			res.Changes = append(res.Changes, domain.ChangeEvent{
				Target: c.target,
				Kind:   domain.ChangeProcessRestart,
				At:     now,
				Detail: map[string]string{
					"what":          "host_reboot",
					"old_boot_time": c.prevBoot.UTC().Format(time.RFC3339),
					"new_boot_time": bt.UTC().Format(time.RFC3339),
				},
			})
		}
		c.prevBoot = bt
	}

	if len(errs) > 0 {
		return res, fmt.Errorf("host %s: %w", c.target, errors.Join(errs...))
	}
	return res, nil
}

func clamp(v, lo, hi float64) float64 { return max(lo, min(hi, v)) }

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// gopsutilSource reads the real host.
type gopsutilSource struct{}

func (gopsutilSource) cpuTimes(ctx context.Context) (cpuTimes, error) {
	ts, err := cpu.TimesWithContext(ctx, false)
	if err != nil {
		return cpuTimes{}, err
	}
	if len(ts) == 0 {
		return cpuTimes{}, errors.New("no cpu times")
	}
	t := ts[0]
	// Guest time is already accounted in User on Linux.
	total := t.User + t.System + t.Idle + t.Nice + t.Iowait + t.Irq + t.Softirq + t.Steal
	idle := t.Idle + t.Iowait
	return cpuTimes{busy: total - idle, total: total}, nil
}

func (gopsutilSource) load1(ctx context.Context) (float64, error) {
	a, err := load.AvgWithContext(ctx)
	if err != nil {
		return 0, err
	}
	return a.Load1, nil
}

func (gopsutilSource) memory(ctx context.Context) (memStats, error) {
	v, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return memStats{}, err
	}
	return memStats{usedPercent: v.UsedPercent, used: v.Used}, nil
}

func (gopsutilSource) swapPercent(ctx context.Context) (float64, error) {
	s, err := mem.SwapMemoryWithContext(ctx)
	if err != nil {
		return 0, err
	}
	if s.Total == 0 {
		return 0, nil
	}
	return s.UsedPercent, nil
}

func (gopsutilSource) disk(ctx context.Context, path string) (diskStats, error) {
	u, err := disk.UsageWithContext(ctx, path)
	if err != nil {
		return diskStats{}, err
	}
	return diskStats{usedPercent: u.UsedPercent, free: u.Free}, nil
}

func (gopsutilSource) net(ctx context.Context) (netStats, error) {
	ios, err := net.IOCountersWithContext(ctx, true)
	if err != nil {
		return netStats{}, err
	}
	var n netStats
	for _, io := range ios {
		if io.Name == "lo" || strings.HasPrefix(io.Name, "lo0") {
			continue
		}
		n.rx += io.BytesRecv
		n.tx += io.BytesSent
	}
	return n, nil
}

func (gopsutilSource) bootTime(ctx context.Context) (time.Time, error) {
	bt, err := gohost.BootTimeWithContext(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("boot time: %w", err)
	}
	if bt > math.MaxInt64 {
		return time.Time{}, fmt.Errorf("boot time: out of range: %d", bt)
	}
	return time.Unix(int64(bt), 0), nil
}
