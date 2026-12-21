// Package change produces change events that do not come from a monitored
// service itself: mtime/size changes of configured files (contents are never
// read) and deploy markers appended by `tersewatch deploy-mark`.
package change

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// TargetName is the pseudo target of the change TargetSet. Events carry the
// real per-target name in ChangeEvent.Target.
const TargetName = config.ReservedChangeTarget

// Field and line limits of deploy markers.
const (
	MaxMarkLineBytes = 4096
	MaxTargetLen     = 128
	MaxVersionLen    = 128
	MaxCommitLen     = 64
	maxMarksPerPoll  = 100
	maxMarkReadBytes = 1 << 20
	// replayWindowBytes is how far back from EOF the first poll looks for
	// recent marks; smaller than the per-poll read budget so the replay
	// completes in that first poll.
	replayWindowBytes = maxMarkReadBytes / 2
)

// DefaultReplayLookback is how old a deploy mark may be to be replayed at
// start (matches the incident.change_lookback default).
const DefaultReplayLookback = 6 * time.Hour

// Option customises New.
type Option func(*options)

type options struct {
	replayLookback time.Duration
}

// WithReplayLookback sets how far back (by mark ts) deploy marks written
// before start are replayed on the first poll; pass
// cfg.Incident.ChangeLookback. Zero or negative disables the replay.
func WithReplayLookback(d time.Duration) Option {
	return func(o *options) { o.replayLookback = d }
}

// New builds the change TargetSet: a metrics-tier mtime watcher (if
// watch_files is set) and a stream-tier deploy marker tail (if
// deploy_marker_file is set). It may have zero collectors.
func New(cfg config.ChangeConfig, iv config.Intervals, opts ...Option) (domain.TargetSet, error) {
	o := options{replayLookback: DefaultReplayLookback}
	for _, opt := range opts {
		opt(&o)
	}
	ts := domain.TargetSet{Target: TargetName}
	if len(cfg.WatchFiles) > 0 {
		w, err := newWatcher(cfg.WatchFiles)
		if err != nil {
			return domain.TargetSet{}, err
		}
		ts.Collectors = append(ts.Collectors, collector.Entry(w, TargetName, domain.TierMetrics, iv))
	}
	if cfg.DeployMarkerFile != "" {
		m := newMarkerTail(cfg.DeployMarkerFile, o.replayLookback)
		ts.Collectors = append(ts.Collectors, collector.Entry(m, TargetName, domain.TierStream, iv))
		ts.Close = m.Close
	}
	return ts, nil
}

// ---------------------------------------------------------------------------
// mtime watcher
// ---------------------------------------------------------------------------

type fileState struct {
	known   bool // a stat succeeded at least once
	missing bool // last stat failed
	mtime   time.Time
	size    int64
}

type watched struct {
	target string
	path   string
	state  fileState
}

// Watcher stats configured files and emits config_change on mtime/size
// change. The first observation of a file is a baseline, not an event.
type Watcher struct {
	files []*watched
	stat  func(string) (fs.FileInfo, error)
	now   func() time.Time
}

func newWatcher(files []config.WatchedFile) (*Watcher, error) {
	w := &Watcher{stat: os.Stat, now: time.Now}
	for i, f := range files {
		if f.Target == "" || f.Path == "" {
			return nil, fmt.Errorf("change.watch_files[%d]: target and path are required", i)
		}
		w.files = append(w.files, &watched{target: f.Target, path: f.Path})
	}
	return w, nil
}

// Name implements domain.Collector.
func (w *Watcher) Name() string { return "change:mtime:metrics" }

// Collect stats every watched file (never opens it). A file that becomes
// missing/unreadable is reported once as an error and retried every tick.
func (w *Watcher) Collect(ctx context.Context) (domain.CollectResult, error) {
	now := w.now()
	res := domain.CollectResult{Target: TargetName, Tier: domain.TierMetrics, At: now}
	var errs []error
	for _, f := range w.files {
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("change watcher: %w", err)
		}
		fi, err := w.stat(f.path)
		if err != nil {
			if !f.state.missing {
				errs = append(errs, fmt.Errorf("stat %s (target %s): %w", f.path, f.target, err))
			}
			f.state.missing = true
			continue
		}
		f.state.missing = false
		mt, sz := fi.ModTime(), fi.Size()
		if f.state.known && (!mt.Equal(f.state.mtime) || sz != f.state.size) {
			res.Changes = append(res.Changes, domain.ChangeEvent{
				Target: f.target,
				Kind:   domain.ChangeConfigChange,
				At:     now,
				Detail: map[string]string{
					"path":      f.path,
					"old_mtime": f.state.mtime.UTC().Format(time.RFC3339Nano),
					"new_mtime": mt.UTC().Format(time.RFC3339Nano),
					"old_size":  strconv.FormatInt(f.state.size, 10),
					"new_size":  strconv.FormatInt(sz, 10),
				},
			})
		}
		f.state = fileState{known: true, mtime: mt, size: sz}
	}
	if len(errs) > 0 {
		return res, fmt.Errorf("change watcher: %w", errors.Join(errs...))
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// Deploy markers
// ---------------------------------------------------------------------------

// DeployMark is one line of the deploy marker file (JSON lines).
type DeployMark struct {
	TS      time.Time `json:"ts"`
	Target  string    `json:"target"`
	Version string    `json:"version"`
	Commit  string    `json:"commit"`
}

// Validate checks required fields and length limits.
func (m DeployMark) Validate() error {
	switch {
	case strings.TrimSpace(m.Target) == "":
		return errors.New("deploy mark: target is required")
	case len(m.Target) > MaxTargetLen:
		return fmt.Errorf("deploy mark: target longer than %d bytes", MaxTargetLen)
	case len(m.Version) > MaxVersionLen:
		return fmt.Errorf("deploy mark: version longer than %d bytes", MaxVersionLen)
	case len(m.Commit) > MaxCommitLen:
		return fmt.Errorf("deploy mark: commit longer than %d bytes", MaxCommitLen)
	case m.Version == "" && m.Commit == "":
		return errors.New("deploy mark: version or commit is required")
	}
	return nil
}

// AppendDeployMark appends m as one JSON line to path (created with 0640 if
// missing) and fsyncs it. A zero TS is set to the current time.
func AppendDeployMark(path string, m DeployMark) error {
	if path == "" {
		return errors.New("deploy mark: marker file path is empty")
	}
	if m.TS.IsZero() {
		m.TS = time.Now()
	}
	m.TS = m.TS.UTC()
	if err := m.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("deploy mark: encode: %w", err)
	}
	b = append(b, '\n')
	if len(b) > MaxMarkLineBytes {
		return fmt.Errorf("deploy mark: line longer than %d bytes", MaxMarkLineBytes)
	}
	// 0640: the deploy script and the daemon may run as different users in
	// one group; the file holds only target/version/commit, no secrets.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640) //nolint:gosec // G302: group read is required, see above
	if err != nil {
		return fmt.Errorf("deploy mark: open %s: %w", path, err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return fmt.Errorf("deploy mark: write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("deploy mark: fsync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("deploy mark: close %s: %w", path, err)
	}
	return nil
}

// MarkerTail tails the deploy marker file and emits deploy events for lines
// appended after start. On the first poll it also replays marks written
// before start whose ts is within the replay lookback (at most
// maxMarksPerPoll, newest kept). Malformed, over-long or incomplete lines are
// skipped. At most maxMarksPerPoll events are returned per poll; reading
// stops there and the remaining lines are returned by the next polls.
type MarkerTail struct {
	tail     *collector.Tailer
	now      func() time.Time
	lookback time.Duration
	started  bool // first poll done
}

func newMarkerTail(path string, lookback time.Duration) *MarkerTail {
	// maxLine+1 so that an over-long line is detectable (and rejected).
	t := collector.NewTailer(path, MaxMarkLineBytes+1, maxMarkReadBytes)
	if lookback > 0 {
		t.SetStartBack(replayWindowBytes)
	}
	return &MarkerTail{tail: t, now: time.Now, lookback: lookback}
}

// Name implements domain.Collector.
func (m *MarkerTail) Name() string { return "change:deploy:stream" }

// Close releases the tailed file.
func (m *MarkerTail) Close() error { return m.tail.Close() }

// Collect reads newly appended marks.
func (m *MarkerTail) Collect(ctx context.Context) (domain.CollectResult, error) {
	now := m.now()
	res := domain.CollectResult{Target: TargetName, Tier: domain.TierStream, At: now}
	replay := !m.started && m.lookback > 0
	m.started = true
	invalid := 0
	var err error
	if replay {
		// Pre-start window: keep only marks with a valid ts within the
		// lookback, and only the newest maxMarksPerPoll of them.
		cutoff := now.Add(-m.lookback)
		err = m.tail.ReadLines(ctx, func(line []byte) {
			ev, tsOK, ok := parseMark(line, now)
			if !ok || !tsOK || ev.At.Before(cutoff) {
				return // old history: not an error
			}
			res.Changes = append(res.Changes, ev)
			if len(res.Changes) > maxMarksPerPoll {
				res.Changes = res.Changes[1:]
			}
		})
	} else {
		err = m.tail.ReadLinesUntil(ctx, func(line []byte) bool {
			ev, _, ok := parseMark(line, now)
			if !ok {
				invalid++
				return true
			}
			res.Changes = append(res.Changes, ev)
			return len(res.Changes) < maxMarksPerPoll // stop at the cap, rest next poll
		})
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return res, nil // no deploy has been marked yet
		}
		return res, fmt.Errorf("deploy marker: %w", err)
	}
	if invalid > 0 {
		return res, fmt.Errorf("deploy marker: skipped %d invalid line(s)", invalid)
	}
	return res, nil
}

// parseMark parses one marker line. tsOK reports whether the line carried a
// valid, non-future ts (otherwise At is now).
func parseMark(line []byte, now time.Time) (ev domain.ChangeEvent, tsOK, ok bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || len(line) > MaxMarkLineBytes || !utf8.Valid(line) {
		return domain.ChangeEvent{}, false, false
	}
	var raw struct {
		TS      string `json:"ts"`
		Target  string `json:"target"`
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return domain.ChangeEvent{}, false, false
	}
	mk := DeployMark{Target: strings.TrimSpace(raw.Target), Version: raw.Version, Commit: raw.Commit}
	if err := mk.Validate(); err != nil {
		return domain.ChangeEvent{}, false, false
	}
	at := now
	if ts, err := time.Parse(time.RFC3339Nano, raw.TS); err == nil && !ts.After(now.Add(time.Minute)) {
		at, tsOK = ts, true
	}
	detail := map[string]string{}
	if mk.Version != "" {
		detail["version"] = mk.Version
	}
	if mk.Commit != "" {
		detail["commit"] = mk.Commit
	}
	return domain.ChangeEvent{Target: mk.Target, Kind: domain.ChangeDeploy, At: at, Detail: detail}, tsOK, true
}
