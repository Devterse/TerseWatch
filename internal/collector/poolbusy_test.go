package collector

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestPoolBusy(t *testing.T) {
	errPoolTimeout := errors.New("pool timeout")
	full := PoolStats{InUse: 1, Size: 1}
	idle := PoolStats{InUse: 0, Size: 1}
	waited := PoolStats{InUse: 0, Size: 1, Waits: 1}
	timedOutWait := PoolStats{InUse: 0, Size: 1, Timeouts: 1}
	refused := errors.New("dial tcp: connection refused")
	tests := []struct {
		name          string
		shared        bool
		err, ctxErr   error
		before, after PoolStats
		extra         []error
		want          bool
	}{
		{"deadline, pool full", true, context.DeadlineExceeded, nil, full, full, nil, true},
		{"wrapped deadline, pool full", true, fmt.Errorf("ping: %w", context.DeadlineExceeded), nil, full, full, nil, true},
		{"canceled, pool full", true, context.Canceled, nil, full, full, nil, true},
		{"ctx expired, opaque error, pool full", true, errors.New("i/o"), context.DeadlineExceeded, full, full, nil, true},
		{"deadline, idle but waited", true, context.DeadlineExceeded, nil, idle, waited, nil, true},
		{"deadline, idle but wait timed out", true, context.DeadlineExceeded, nil, idle, timedOutWait, nil, true},
		{"deadline, idle, no wait", true, context.DeadlineExceeded, nil, idle, idle, nil, false},
		{"extra timeout error, pool full", true, errPoolTimeout, nil, full, full, []error{errPoolTimeout}, true},
		{"extra timeout error not given", true, errPoolTimeout, nil, full, full, nil, false},
		{"refused, pool full", true, refused, nil, full, full, nil, false},
		{"refused, idle", true, refused, nil, idle, idle, nil, false},
		{"not shared", false, context.DeadlineExceeded, nil, full, full, nil, false},
		{"no error", true, nil, nil, full, full, nil, false},
		{"unknown size", true, context.DeadlineExceeded, nil, PoolStats{InUse: 1}, PoolStats{InUse: 1}, nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := PoolBusy(tc.shared, tc.err, tc.ctxErr, tc.before, tc.after, tc.extra...); got != tc.want {
				t.Fatalf("PoolBusy=%v, want %v", got, tc.want)
			}
		})
	}
}
