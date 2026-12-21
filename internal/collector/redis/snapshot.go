package redis

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

const (
	slowArgMaxLen = 64 // characters kept of the command name / key
)

type snapshotter struct {
	inst    *instance
	timeout time.Duration
}

// Snapshot captures summarised INFO (memory, stats, clients, keyspace) and
// SLOWLOG GET 10 with arguments truncated: only the command and its first
// argument (usually the key) are kept; values are never included.
func (s *snapshotter) Snapshot(ctx context.Context) (domain.Evidence, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*s.timeout)
	defer cancel()
	in := s.inst
	ev := domain.Evidence{Target: in.name, At: in.now()}
	info, infoErr := in.info(ctx)
	if infoErr == nil {
		ev.Items = append(ev.Items, infoItems(in.name, info)...)
	} else {
		in.log.Warn("snapshot: INFO unavailable", "err", infoErr)
	}
	v, slowErr := in.cmd.Do(ctx, "SLOWLOG", "GET", slowlogGetSize)
	if slowErr == nil {
		ev.Items = append(ev.Items, slowlogItems(in.name, parseSlowlog(v))...)
	} else {
		in.log.Warn("snapshot: SLOWLOG unavailable", "err", slowErr)
	}
	if infoErr != nil && slowErr != nil {
		return ev, fmt.Errorf("redis %s snapshot: %w", in.name, infoErr)
	}
	return ev, nil
}

// infoSections lists the INFO fields summarised per evidence line.
var infoSections = []struct {
	title  string
	fields []string
}{
	{"memory", []string{"used_memory_human", "used_memory_peak_human", "maxmemory_human", "maxmemory_policy", "mem_fragmentation_ratio"}},
	{"stats", []string{"instantaneous_ops_per_sec", "evicted_keys", "expired_keys", "keyspace_hits", "keyspace_misses", "rejected_connections", "total_connections_received"}},
	{"clients", []string{"connected_clients", "blocked_clients", "maxclients"}},
	{"server", []string{"redis_version", "uptime_in_seconds", "role"}},
}

func infoItems(target string, m map[string]string) []domain.EvidenceItem {
	sums := InfoSummaries(m)
	items := make([]domain.EvidenceItem, 0, len(sums))
	for _, s := range sums {
		items = append(items, domain.EvidenceItem{Kind: domain.EvidenceRedisInfo, Target: target, Summary: s, Priority: domain.PriorityLockOrQ})
	}
	return items
}

// Evidence summary formats of the Redis Snapshotter, exported so other
// packages (the AI eval fixtures) render byte-identical summaries.

// EmptySlowlogSummary is the slowlog evidence when SLOWLOG GET is empty.
const EmptySlowlogSummary = "redis SLOWLOG: empty"

// InfoSummaries renders parsed INFO fields as one line per section
// (memory, stats, clients, server; a section with none of its fields is
// skipped) followed by a keyspace line (db0..dbN sorted, at most 16).
func InfoSummaries(m map[string]string) []string {
	var out []string
	for _, sec := range infoSections {
		var parts []string
		for _, f := range sec.fields {
			if v, ok := m[f]; ok {
				parts = append(parts, f+"="+strings.TrimSpace(v))
			}
		}
		if len(parts) == 0 {
			continue
		}
		line := "redis INFO " + sec.title + ": " + strings.Join(parts, " ")
		out = append(out, line)
	}
	var dbs []string
	for k, v := range m {
		if strings.HasPrefix(k, "db") && len(k) > 2 && k[2] >= '0' && k[2] <= '9' {
			dbs = append(dbs, k+"("+strings.TrimSpace(v)+")")
		}
	}
	sort.Strings(dbs)
	if len(dbs) > 0 {
		if len(dbs) > 16 {
			dbs = append(dbs[:16], fmt.Sprintf("…(+%d dbs)", len(dbs)-16))
		}
		out = append(out, "redis INFO keyspace: "+strings.Join(dbs, " "))
	}
	return out
}

func slowlogItems(target string, entries []slowEntry) []domain.EvidenceItem {
	if len(entries) == 0 {
		return []domain.EvidenceItem{{Kind: domain.EvidenceQuery, Target: target, Summary: EmptySlowlogSummary, Priority: domain.PriorityLockOrQ}}
	}
	items := make([]domain.EvidenceItem, 0, len(entries))
	for _, e := range entries {
		items = append(items, domain.EvidenceItem{Kind: domain.EvidenceQuery, Target: target,
			Summary: SlowlogSummary(e.id, e.at, e.duration, e.args), Priority: domain.PriorityLockOrQ})
	}
	return items
}

// SlowlogSummary renders one SLOWLOG entry: id, start time (RFC 3339 UTC),
// duration and the command with only its first argument (usually the key),
// both cut to 64 runes; the remaining arguments (values) become a count.
func SlowlogSummary(id int64, at time.Time, took time.Duration, args []string) string {
	return fmt.Sprintf("redis slowlog #%d at %s took %s: %s", id, at.UTC().Format(time.RFC3339), took, summariseArgs(args))
}

// summariseArgs keeps the command name and first argument (truncated) and
// replaces the remaining arguments (values) with a count.
func summariseArgs(args []string) string {
	if len(args) == 0 {
		return "(no args)"
	}
	out := truncate(strings.ToUpper(args[0]), slowArgMaxLen)
	if len(args) > 1 {
		out += " " + truncate(args[1], slowArgMaxLen)
	}
	if len(args) > 2 {
		out += fmt.Sprintf(" …(+%d args)", len(args)-2)
	}
	return out
}

// truncate keeps the first n runes of s and appends textutil.Ellipsis when
// it cut (so a cut result is n+1 runes, as before the textutil move).
func truncate(s string, n int) string {
	if cut := textutil.TruncateRunes(s, n); len(cut) < len(s) {
		return cut + textutil.Ellipsis
	}
	return s
}
