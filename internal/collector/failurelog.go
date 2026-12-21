package collector

import (
	"log/slog"
	"regexp"
	"sync"
)

// FailureLog logs the reason a liveness check fails without repeating it
// every tick: Warn on the first failure and whenever the reason changes, Info
// on recovery. Liveness failures are observations (Up=false), not collector
// errors, so the scheduler's once-per-streak Warn never sees them; without
// this an auth error or an ACL NOPERM would only show as "down".
//
// The zero value is ready to use; it is safe for concurrent use.
type FailureLog struct {
	mu      sync.Mutex
	failing bool
	reason  string
}

// Fail records a failed check. msg is the log message; err must not carry
// secrets (callers pass driver errors that never include DSNs/passwords).
func (f *FailureLog) Fail(log *slog.Logger, msg string, err error) {
	reason := failureReason(err)
	f.mu.Lock()
	changed := !f.failing || reason != f.reason
	f.failing, f.reason = true, reason
	f.mu.Unlock()
	if changed {
		log.Warn(msg, "err", err)
	} else {
		log.Debug(msg, "err", err)
	}
}

// OK records a successful check and logs msg at Info if it was failing.
func (f *FailureLog) OK(log *slog.Logger, msg string) {
	f.mu.Lock()
	was := f.failing
	f.failing, f.reason = false, ""
	f.mu.Unlock()
	if was {
		log.Info(msg)
	}
}

// portRe matches ":<port>" so an ephemeral local port in an error
// ("read tcp 127.0.0.1:53122->10.0.0.5:6379: i/o timeout") does not make
// every failure look like a new reason.
var portRe = regexp.MustCompile(`:\d+`)

func failureReason(err error) string {
	if err == nil {
		return ""
	}
	return portRe.ReplaceAllString(err.Error(), ":N")
}
