// Package logcollector tails a log file and reports new lines matching error
// patterns as LogEvents (with a normalised Template for dedupe). It keeps the
// last distinct error templates in a bounded ring for incident snapshots.
//
// Metrics, emitted on every poll that could read the file (including 0):
//   - "log.errors": matching error lines seen in the last 60s (ErrorWindow),
//     a sliding window keyed by the collector clock. Its meaning does not
//     depend on the poll interval, so a rule "log.errors > 10 for 1m" means
//     "more than 10 errors per minute, sustained for a minute".
//   - "log.errors_poll": matching lines seen in this poll only.
//
// While the file cannot be opened or read (missing, EACCES, ...) no metric is
// emitted and Collect returns the error, so the series goes stale (the rule
// engine's no-data handling applies) instead of reporting a false 0. The
// transition to unreadable is logged once at Warn, the way back at Info.
//
// The window is kept in ErrorWindow/time.Second one-second buckets (a fixed
// ring), so memory is bounded regardless of poll rate or error volume.
// Lines are attributed to the poll that read them.
package logcollector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

const (
	// MaxEventsPerPoll caps LogEvents returned by one Collect (the count
	// metric still counts every match).
	MaxEventsPerPoll = 200
	// DefaultRecent is the number of distinct templates kept for snapshots.
	DefaultRecent       = 20
	defaultMaxLine      = 2048
	maxReadPerPoll      = 4 << 20
	snapshotMessageClip = 300

	// ErrorWindow is the sliding window of the "log.errors" metric.
	ErrorWindow = time.Minute
	// MetricErrors is the windowed error count; MetricErrorsPoll the
	// per-poll count.
	MetricErrors     = domain.MetricLogErrors
	MetricErrorsPoll = "log.errors_poll"
)

// Collector is the stream-tier log tail collector; it also implements
// domain.Snapshotter.
type Collector struct {
	target   string
	tail     *collector.Tailer
	patterns []pattern
	now      func() time.Time
	log      *slog.Logger

	unreadable bool // last poll failed to open/read the file (Collect only)

	mu     sync.Mutex // guards recent (Snapshot may run concurrently with Collect)
	recent *recentRing

	window *errorWindow // only touched by Collect (never concurrent with itself)
}

// Option configures the log collector.
type Option func(*Collector)

// WithLogger sets the logger (default: discard).
func WithLogger(l *slog.Logger) Option {
	return func(c *Collector) {
		if l != nil {
			c.log = l
		}
	}
}

// New builds the TargetSet of a log target.
func New(t config.Target, iv config.Intervals, opts ...Option) (domain.TargetSet, error) {
	if t.Name == "" {
		return domain.TargetSet{}, errors.New("log: target name is required")
	}
	if t.Log == nil || t.Log.Path == "" {
		return domain.TargetSet{}, fmt.Errorf("log target %q: path is required", t.Name)
	}
	c, err := newCollector(t.Name, t.Log.Path, t.Log.Patterns, t.Log.MaxLineBytes)
	if err != nil {
		return domain.TargetSet{}, err
	}
	for _, o := range opts {
		o(c)
	}
	return domain.TargetSet{
		Target:      t.Name,
		Collectors:  []domain.ScheduledCollector{collector.Entry(c, t.Name, domain.TierStream, iv)},
		Snapshotter: c,
		Close:       c.Close,
	}, nil
}

func newCollector(target, path string, patterns []string, maxLine int) (*Collector, error) {
	if len(patterns) == 0 {
		patterns = []string{`\bERROR\b`}
	}
	if maxLine <= 0 {
		maxLine = defaultMaxLine
	}
	res := make([]pattern, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("log target %q: pattern %q: %w", target, p, err)
		}
		res = append(res, pattern{re: re, lit: requiredLiteral(p)})
	}
	return &Collector{
		target:   target,
		tail:     collector.NewTailer(path, maxLine, maxReadPerPoll),
		patterns: res,
		now:      time.Now,
		log:      slog.New(slog.DiscardHandler),
		recent:   newRecentRing(DefaultRecent),
		window:   newErrorWindow(ErrorWindow),
	}, nil
}

// Name implements domain.Collector.
func (c *Collector) Name() string { return "log:" + c.target + ":stream" }

// Close releases the tailed file.
func (c *Collector) Close() error { return c.tail.Close() }

// Collect reads lines appended since the last poll.
func (c *Collector) Collect(ctx context.Context) (domain.CollectResult, error) {
	now := c.now()
	res := domain.CollectResult{Target: c.target, Tier: domain.TierStream, At: now}
	count := 0
	var matched []domain.LogEvent
	err := c.tail.ReadLines(ctx, func(line []byte) {
		if !c.match(line) {
			return
		}
		count++
		if len(matched) >= MaxEventsPerPoll {
			return
		}
		msg := toValidUTF8(line)
		matched = append(matched, domain.LogEvent{
			Target:   c.target,
			At:       now,
			Level:    detectLevel(msg),
			Template: Template(msg),
			Message:  msg,
		})
	})
	res.Logs = matched
	c.window.add(now, count)
	unreadable := isUnreadable(err)
	if !unreadable {
		res.Metrics = []domain.Metric{
			{Target: c.target, Name: MetricErrors, Value: float64(c.window.sum(now)), Unit: "count", At: now},
			{Target: c.target, Name: MetricErrorsPoll, Value: float64(count), Unit: "count", At: now},
		}
	}
	c.noteReadable(unreadable, err)
	if len(matched) > 0 {
		c.mu.Lock()
		for _, e := range matched {
			c.recent.add(e)
		}
		c.mu.Unlock()
	}
	if err != nil {
		return res, fmt.Errorf("log %s: %w", c.target, err)
	}
	return res, nil
}

// isUnreadable reports whether a tail error means the file could not be
// opened or read (missing, permission denied, I/O error): every such error
// from the os package is a *fs.PathError. A cancelled or timed-out read is
// not: the lines read so far are valid and the metrics are still emitted.
func isUnreadable(err error) bool {
	var pe *fs.PathError
	return err != nil && errors.As(err, &pe)
}

// noteReadable logs the transitions between readable and unreadable once.
func (c *Collector) noteReadable(unreadable bool, err error) {
	switch {
	case unreadable && !c.unreadable:
		c.log.Warn("log file unreadable: log.errors is not reported until it can be read",
			"target", c.target, "err", err)
	case !unreadable && c.unreadable && err == nil:
		c.log.Info("log file readable again: log.errors reported", "target", c.target)
	}
	if unreadable || err == nil {
		c.unreadable = unreadable
	}
}

func (c *Collector) match(line []byte) bool {
	for _, p := range c.patterns {
		if p.lit != nil && !bytes.Contains(line, p.lit) {
			continue // cannot match: the required literal is absent
		}
		if p.re.Match(line) {
			return true
		}
	}
	return false
}

// pattern is a compiled error pattern plus a literal every match must
// contain (nil when none is known). The literal is a cheap prefilter:
// Go's regexp has no literal-scan fast path for patterns that start with an
// assertion such as \b, so the default \bERROR\b costs ~1-2µs per
// non-matching line without it.
type pattern struct {
	re  *regexp.Regexp
	lit []byte
}

// requiredLiteral returns a case-sensitive literal that every match of the
// pattern must contain, or nil. It only looks at a top-level literal or the
// literal children of a top-level concatenation (each child of a concat must
// match, so each literal child is required; empty-width assertions such as
// \b, ^, $ are skipped). Case-folded literals, alternations, repeats and
// anything else yield nil, which simply disables the prefilter.
func requiredLiteral(expr string) []byte {
	re, err := syntax.Parse(expr, syntax.Perl) // the flags regexp.Compile uses
	if err != nil {
		return nil
	}
	var best string
	consider := func(sub *syntax.Regexp) {
		for sub.Op == syntax.OpCapture {
			sub = sub.Sub[0]
		}
		if lit, ok := literalOf(sub); ok && len(lit) > len(best) {
			best = lit
		}
	}
	for re.Op == syntax.OpCapture {
		re = re.Sub[0]
	}
	if re.Op == syntax.OpConcat {
		for _, sub := range re.Sub {
			consider(sub)
		}
	} else {
		consider(re)
	}
	if best == "" {
		return nil
	}
	return []byte(best)
}

// literalOf returns the UTF-8 text of a case-sensitive literal node. A
// literal holding U+FFFD is refused: regexp matches it against invalid
// UTF-8 bytes, which bytes.Contains would not find.
func literalOf(re *syntax.Regexp) (string, bool) {
	if re.Op != syntax.OpLiteral || re.Flags&syntax.FoldCase != 0 {
		return "", false
	}
	for _, r := range re.Rune {
		if r == utf8.RuneError {
			return "", false
		}
	}
	return string(re.Rune), true
}

// Snapshot implements domain.Snapshotter: the most recent distinct error
// templates (newest first). Messages are raw (truncated) and must go
// through masking before reaching AI.
func (c *Collector) Snapshot(_ context.Context) (domain.Evidence, error) {
	c.mu.Lock()
	entries := c.recent.newestFirst()
	c.mu.Unlock()
	ev := domain.Evidence{Target: c.target, At: c.now()}
	for _, e := range entries {
		ev.Items = append(ev.Items, domain.EvidenceItem{
			Kind:     domain.EvidenceLog,
			Target:   c.target,
			Summary:  TemplateLine(e.count, e.last, e.message),
			Priority: domain.PriorityLog,
		})
	}
	return ev, nil
}

// TemplateLine renders one deduplicated error-log evidence line: how many
// times the template was seen, when last (RFC 3339 UTC) and its latest
// message cut to 300 bytes on a rune boundary (a cut adds
// textutil.Ellipsis). Exported so other packages (the AI eval fixtures)
// render byte-identical summaries.
func TemplateLine(count int, last time.Time, msg string) string {
	return fmt.Sprintf("[x%d, last %s] %s", count, last.UTC().Format(time.RFC3339), clip(msg, snapshotMessageClip))
}

func toValidUTF8(b []byte) string {
	s := string(b)
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	return s
}

// clip cuts s to at most n bytes on a rune boundary and marks a cut with
// textutil.Ellipsis (so a cut result is up to n bytes + the ellipsis).
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return textutil.TruncateBytes(s, n) + textutil.Ellipsis
}

var levelRe = regexp.MustCompile(`\b(FATAL|CRITICAL|PANIC|ERROR|ERR|SEVERE|WARN|WARNING)\b`)

func detectLevel(s string) string {
	m := levelRe.FindString(strings.ToUpper(textutil.TruncateBytes(s, 256)))
	switch m {
	case "":
		return "ERROR"
	case "ERR", "SEVERE":
		return "ERROR"
	case "WARNING":
		return "WARN"
	case "CRITICAL", "PANIC":
		return "FATAL"
	default:
		return m
	}
}

// Template normalisation patterns, applied in order.
var (
	reUUID   = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reDQuote = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	reSQuote = regexp.MustCompile(`'(?:[^'\\]|\\.)*'`)
	reHex0x  = regexp.MustCompile(`(?i)\b0x[0-9a-f]+\b`)
	reHexID  = regexp.MustCompile(`(?i)\b[0-9a-f]*[0-9][0-9a-f]*[a-f][0-9a-f]*\b|\b[0-9a-f]*[a-f][0-9a-f]*[0-9][0-9a-f]*\b`)
	reNumber = regexp.MustCompile(`\d+(?:\.\d+)?`)
	reSpaces = regexp.MustCompile(`\s+`)
)

// Template normalises a log message for dedupe: UUIDs, quoted strings, hex
// ids (8+ chars mixing digits and a-f), 0x literals and numbers are replaced
// by placeholders.
func Template(msg string) string {
	s := reUUID.ReplaceAllString(msg, "<uuid>")
	s = reDQuote.ReplaceAllString(s, "<str>")
	s = reSQuote.ReplaceAllString(s, "<str>")
	s = reHex0x.ReplaceAllString(s, "<hex>")
	s = reHexID.ReplaceAllStringFunc(s, func(m string) string {
		if len(m) >= 8 {
			return "<hex>"
		}
		return m
	})
	s = reNumber.ReplaceAllString(s, "<n>")
	s = reSpaces.ReplaceAllString(strings.TrimSpace(s), " ")
	return clip(s, 512)
}

// recentRing keeps the last n distinct templates (LRU by last occurrence).
type recentRing struct {
	n     int
	order []string // oldest first
	byTpl map[string]*recentEntry
}

type recentEntry struct {
	message string
	count   int
	last    time.Time
}

func newRecentRing(n int) *recentRing {
	return &recentRing{n: n, byTpl: make(map[string]*recentEntry, n)}
}

func (r *recentRing) add(e domain.LogEvent) {
	if ent, ok := r.byTpl[e.Template]; ok {
		ent.count++
		ent.last = e.At
		ent.message = e.Message
		r.moveToBack(e.Template)
		return
	}
	if len(r.order) >= r.n {
		oldest := r.order[0]
		r.order = r.order[1:]
		delete(r.byTpl, oldest)
	}
	r.byTpl[e.Template] = &recentEntry{message: e.Message, count: 1, last: e.At}
	r.order = append(r.order, e.Template)
}

func (r *recentRing) moveToBack(tpl string) {
	for i, t := range r.order {
		if t == tpl {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	r.order = append(r.order, tpl)
}

func (r *recentRing) newestFirst() []recentEntry {
	out := make([]recentEntry, 0, len(r.order))
	for i := len(r.order) - 1; i >= 0; i-- {
		out = append(out, *r.byTpl[r.order[i]])
	}
	return out
}

// errorWindow counts events over a sliding window using one-second buckets
// in a fixed ring (len = window in seconds), keyed by unix second of the
// collector clock. A bucket whose second does not match is stale and is
// reset on reuse; sum only counts buckets inside (now-window, now], so a
// clock jump backwards ignores "future" buckets instead of double counting.
type errorWindow struct {
	buckets []windowBucket
}

type windowBucket struct {
	sec   int64
	count int
}

func newErrorWindow(w time.Duration) *errorWindow {
	n := int(w / time.Second)
	if n < 1 {
		n = 1
	}
	return &errorWindow{buckets: make([]windowBucket, n)}
}

func (w *errorWindow) slot(sec int64) *windowBucket {
	n := int64(len(w.buckets))
	return &w.buckets[((sec%n)+n)%n]
}

func (w *errorWindow) add(at time.Time, count int) {
	if count <= 0 {
		return
	}
	sec := at.Unix()
	b := w.slot(sec)
	if b.sec != sec {
		*b = windowBucket{sec: sec}
	}
	b.count += count
}

func (w *errorWindow) sum(now time.Time) int {
	cur := now.Unix()
	oldest := cur - int64(len(w.buckets)) // exclusive
	total := 0
	for _, b := range w.buckets {
		if b.count > 0 && b.sec > oldest && b.sec <= cur {
			total += b.count
		}
	}
	return total
}
