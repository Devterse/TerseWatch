package collector

import (
	"context"
	"errors"
)

// PoolStats is the connection pool occupancy the liveness pool-busy rule
// looks at. Waits and Timeouts are monotonic counters (a source that has no
// separate timeout counter leaves Timeouts at zero).
type PoolStats struct {
	InUse    int
	Size     int // maximum open connections
	Waits    uint64
	Timeouts uint64
}

// PoolBusy reports whether a failed liveness ping should be read as "the
// shared connection was busy" rather than "the server is down".
//
// It only applies when liveness shares the single connection with the other
// tiers (max_conns == 1): if the ping failed because its context expired (or
// with one of the source's own pool-timeout errors) while the pool was fully
// in use, or the ping had to wait for a connection, the query holding the
// connection is itself proof the server answered recently. A genuinely dead
// server is still detected: the busy query fails, frees the connection, and
// the next ping fails normally.
//
// err is the ping error (non-nil), ctxErr the ping context's Err(),
// before/after the pool stats around the ping and timeoutErrs extra errors
// that count as a timeout (e.g. go-redis ErrPoolTimeout).
func PoolBusy(shared bool, err, ctxErr error, before, after PoolStats, timeoutErrs ...error) bool {
	if !shared || err == nil {
		return false
	}
	timedOut := ctxErr != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
	for _, te := range timeoutErrs {
		timedOut = timedOut || errors.Is(err, te)
	}
	if !timedOut {
		return false
	}
	poolFull := before.Size > 0 && before.InUse >= before.Size
	waited := after.Waits > before.Waits || after.Timeouts > before.Timeouts
	return poolFull || waited
}
