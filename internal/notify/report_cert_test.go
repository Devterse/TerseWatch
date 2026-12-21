package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// The certificate section lists hosts expiring within 30 days, soonest
// first, from the latest raw value; a host under two targets appears once
// with its newest value.
func TestBuildReportCertSection(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	key := "|" + domain.MetricTLSCertDaysLeft
	st := &reportStore{series: map[string][]domain.MetricPoint{
		// latest 12.6 days (an older point said 13)
		"web" + key + "{host=example.com}|raw":      {{At: now.Add(-2 * time.Hour), Value: 13}, {At: now.Add(-time.Minute), Value: 12.6}},
		"web" + key + "{host=old.example.com}|raw":  {{At: now.Add(-time.Minute), Value: -2.5}},
		"web" + key + "{host=fine.example.com}|raw": {{At: now.Add(-time.Minute), Value: 80}},
		// same host via the api target: older value ignored
		"api" + key + "{host=example.com}|raw":     {{At: now.Add(-time.Hour), Value: 3}},
		"api" + key + "{host=api.example.com}|raw": {{At: now.Add(-time.Minute), Value: 0.4}},
		// a host only seen longer ago than raw retention (48h) is not reported
		"api" + key + "{host=gone.example.com}|raw": {{At: now.Add(-50 * time.Hour), Value: 1}},
	}}
	targets := []config.Target{{Name: "web", Type: config.TypeHTTP}, {Name: "api", Type: config.TypeHTTP}}
	got, err := BuildReport(context.Background(), st, targets, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	want := "\n🔒 인증서 만료\n- old.example.com 만료됨\n- api.example.com 1일 미만 남음\n- example.com 12일 남음\n"
	if !strings.Contains(got+"\n", want) {
		t.Errorf("missing %q in:\n%s", want, got)
	}
	for _, bad := range []string{"fine.example.com", "gone.example.com", "example.com 3일"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q in:\n%s", bad, got)
		}
	}
	if strings.Contains(got, "조회 실패") {
		t.Errorf("failure listed:\n%s", got)
	}
}

// No section when no host is within 30 days, or no https target exists; the
// certificate lookup never adds "데이터 부족" noise for plain-http targets.
func TestBuildReportCertSectionNone(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	st := &reportStore{series: map[string][]domain.MetricPoint{
		// still 30+ days left now (extrapolated from 1 minute ago)
		"web|" + domain.MetricTLSCertDaysLeft + "{host=example.com}|raw": {{At: now.Add(-time.Minute), Value: 30.01}},
	}}
	for _, targets := range [][]config.Target{
		{{Name: "web", Type: config.TypeHTTP}},
		{{Name: "plain", Type: config.TypeHTTP}},
	} {
		got, err := BuildReport(context.Background(), st, targets, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "인증서") || strings.Contains(got, domain.MetricTLSCertDaysLeft) {
			t.Errorf("unexpected certificate output:\n%s", got)
		}
	}
}

// A store failure of the certificate lookup is listed, not fatal.
func TestBuildReportCertStoreFailure(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	st := &reportStore{series: map[string][]domain.MetricPoint{}, err: errors.New("db locked")}
	got, err := BuildReport(context.Background(), st, []config.Target{{Name: "web", Type: config.TypeHTTP}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "web 인증서") {
		t.Errorf("failure not listed:\n%s", got)
	}
}

// Days left are extrapolated from the newest point's age: a certificate
// whose last point (0.3 days) was written 20h ago, because the probe of a
// verifying target fails once it expires, reads "만료됨", not "1일 미만
// 남음". A host stays listed while its newest point is within raw retention
// (30h old: 20 − 1.25 = 18.75 days), not only 24h.
func TestBuildReportCertExtrapolated(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	key := "|" + domain.MetricTLSCertDaysLeft
	st := &reportStore{series: map[string][]domain.MetricPoint{
		"web" + key + "{host=example.com}|raw":     {{At: now.Add(-20 * time.Hour), Value: 0.3}},
		"web" + key + "{host=old.example.com}|raw": {{At: now.Add(-30 * time.Hour), Value: 20}},
		"web" + key + "{host=ok.example.com}|raw":  {{At: now.Add(-47 * time.Hour), Value: 31.5}}, // 29.54 now
	}}
	got, err := BuildReport(context.Background(), st, []config.Target{{Name: "web", Type: config.TypeHTTP}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	want := "\n🔒 인증서 만료\n- example.com 만료됨\n- old.example.com 18일 남음\n- ok.example.com 29일 남음\n"
	if !strings.Contains(got+"\n", want) {
		t.Errorf("missing %q in:\n%s", want, got)
	}
	if certLookback != domain.DefaultRetention().Raw {
		t.Errorf("certLookback = %v, want raw retention %v", certLookback, domain.DefaultRetention().Raw)
	}
}

func TestCertLeft(t *testing.T) {
	for days, want := range map[float64]string{-1: "만료됨", 0: "만료됨", 0.2: "1일 미만 남음", 1: "1일 남음", 12.9: "12일 남음", 29.99: "29일 남음"} {
		if got := certLeft(days); got != want {
			t.Errorf("certLeft(%v) = %q, want %q", days, got, want)
		}
	}
}
