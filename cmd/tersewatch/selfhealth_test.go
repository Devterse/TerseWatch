package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/selfhealth"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

// A closed store makes every SaveResult fail: after fail_after writes the
// tracker is unhealthy, one MsgSelf notice is sent, and a successful write
// on a working store recovers it.
func TestHealthStoreRecordsSaveResult(t *testing.T) {
	n := testutil.NewNotifier("fake")
	tr := selfhealth.New(2, selfhealth.WithNotifier(n))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = tr.Run(ctx) }()

	good := openStore(t)
	bad := openStore(t)
	if err := bad.Close(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	up := true
	r := domain.CollectResult{Target: "h", At: now, Up: &up, Metrics: []domain.Metric{{Target: "h", Name: "cpu.percent", Value: 1, At: now}}}

	hs := healthStore{bad, tr}
	for range 2 {
		if err := hs.SaveResult(ctx, r); err == nil {
			t.Fatal("closed store must fail")
		}
	}
	ok, reason := tr.Status()
	if ok || !strings.HasPrefix(reason, "storage: ") {
		t.Fatalf("status = %v %q", ok, reason)
	}
	if err := (healthStore{good, tr}).SaveResult(ctx, r); err != nil {
		t.Fatal(err)
	}
	if ok, _ := tr.Status(); !ok {
		t.Fatal("successful write must recover storage")
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(n.Sends()) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	sent := n.Sends()
	if len(sent) != 2 || sent[0].Kind != domain.MsgSelf ||
		!strings.HasPrefix(sent[0].Text, "⚠️ TerseWatch 자체 오류: storage — ") ||
		!strings.HasSuffix(sent[0].Text, "(알림 기록이 저장되지 않고 있습니다)") ||
		sent[1].Text != "✅ TerseWatch 자체 오류 해소: storage" {
		t.Fatalf("sent = %+v", sent)
	}
}

func TestHeartbeatMask(t *testing.T) {
	const token = "123456:SECRET-TOKEN-abcdef"
	mask, err := heartbeatMask([]string{`order-\d+`}, token)
	if err != nil {
		t.Fatal(err)
	}
	got := mask("storage: " + token + " admin@example.com order-42")
	if strings.Contains(got, token) || strings.Contains(got, "admin@example.com") || strings.Contains(got, "order-42") {
		t.Fatalf("not masked: %q", got)
	}
	if _, err := heartbeatMask([]string{"("}, token); err == nil {
		t.Fatal("invalid pattern must fail")
	}
}

// Regression (review R2 finding 2): with a full disk, the change source's
// empty results (nothing to write) used to count as successful writes and
// reset the failure count, so storage never reached fail_after with few
// targets.
func TestHealthStoreEmptyResultsDoNotResetFailures(t *testing.T) {
	tr := selfhealth.New(3)
	bad := openStore(t)
	if err := bad.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now()
	up := true
	write := domain.CollectResult{Target: "h", At: now, Up: &up}
	empty := domain.CollectResult{Target: "change", At: now}
	hs := healthStore{bad, tr}
	for i := range 10 {
		if err := hs.SaveResult(ctx, write); err == nil {
			t.Fatal("closed store must fail a real write")
		}
		if i%2 == 1 {
			if err := hs.SaveResult(ctx, empty); err != nil {
				t.Fatalf("empty result: %v", err)
			}
		}
	}
	if ok, _ := tr.Status(); ok {
		t.Fatal("10 failed writes interleaved with empty results: storage still healthy")
	}

	// Each kind of content counts as a write.
	for name, r := range map[string]domain.CollectResult{
		"up":      {Target: "h", At: now, Up: &up},
		"metrics": {Target: "h", At: now, Metrics: []domain.Metric{{Name: "cpu.percent", Value: 1}}},
		"changes": {Target: "h", At: now, Changes: []domain.ChangeEvent{{Kind: domain.ChangeDeploy, At: now}}},
		"logs":    {Target: "h", At: now, Logs: []domain.LogEvent{{At: now, Message: "ERROR x"}}},
	} {
		tr1 := selfhealth.New(1)
		_ = healthStore{bad, tr1}.SaveResult(ctx, r)
		if ok, _ := tr1.Status(); ok {
			t.Errorf("%s: failed write not recorded", name)
		}
	}
}

// Regression (review R2 finding 7): the recorded error is fully masked
// before it is cut to the stored length, so a secret crossing the cut
// cannot leak its prefix into the /fail body or the MsgSelf notice.
func TestHealthTrackerMasksBeforeTruncating(t *testing.T) {
	const token = "123456:SECRET-TOKEN-abcdef"
	mask, err := heartbeatMask(nil, token)
	if err != nil {
		t.Fatal(err)
	}
	tr := newHealthTracker(1, mask, nil, nil)
	for _, pad := range []int{280, 285, 290, 295} {
		tr.Record(selfhealth.ComponentStorage, errors.New(strings.Repeat("x", pad)+" admin@example.com "+token))
		_, reason := tr.Status()
		if strings.Contains(reason, "admin@") || strings.Contains(reason, "123456:SEC") {
			t.Fatalf("pad %d: secret prefix leaked: %q", pad, reason)
		}
	}
}
