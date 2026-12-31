package main

import (
	"context"
	"log/slog"

	"github.com/Devterse/TerseWatch/internal/ai"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/selfhealth"
)

// healthStore records the outcome of every SaveResult (the collector sink's
// write path) that writes something as the "storage" self-health component.
type healthStore struct {
	store  resultSaver
	health *selfhealth.Tracker
}

// SaveResult implements resultSaver. A result with nothing to write (no
// metrics, no up flag, no changes, no logs; e.g. the change source on a
// quiet tick) never touches the database, so its nil error is not a
// successful write and is not recorded: otherwise frequent empty results
// would reset the failure count of a full disk before it reaches
// fail_after.
func (s healthStore) SaveResult(ctx context.Context, r domain.CollectResult) error {
	err := s.store.SaveResult(ctx, r)
	if err == nil && r.Empty() {
		return nil
	}
	s.health.Record(selfhealth.ComponentStorage, err)
	return err
}

// heartbeatMask masks a self-health reason before it leaves the host: the
// AI masking pipeline (secrets, PII) plus the bot token. The daemon applies
// it to every recorded error before the tracker truncates it (so a secret
// cut at the length limit cannot escape the mask) and again to the /fail
// body.
func heartbeatMask(extraPatterns []string, token string) (func(string) string, error) {
	m, err := ai.NewMasker(extraPatterns)
	if err != nil {
		return nil, err
	}
	return func(s string) string { return m.Mask(notify.RedactSecret(s, token)) }, nil
}

// newHealthTracker builds the daemon's self-health tracker. mask (see
// heartbeatMask) is applied to every recorded error before it is truncated
// and stored, so the /fail reason and the MsgSelf notice carry only masked
// text.
func newHealthTracker(failAfter int, mask func(string) string, logger *slog.Logger, n domain.Notifier) *selfhealth.Tracker {
	return selfhealth.New(failAfter, selfhealth.WithLogger(logger), selfhealth.WithNotifier(n), selfhealth.WithRedact(mask))
}
