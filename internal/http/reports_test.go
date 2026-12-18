// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/reports"
)

// TestHandleGetFailoverReport verifies the failover report route aggregates
// operations.yaml history via reports.FailoverUsage (FR-10.2).
func TestHandleGetFailoverReport(t *testing.T) {
	p := newTestProjectForProviderSwitch(t)
	s := testServerWithAppProviders()

	if err := p.SwitchAgentProvider("failed-over-agent", "gemini-cloud", "gemini-2.5-flash", "seed failover", true); err != nil {
		t.Fatalf("seeding failover state: %v", err)
	}
	if err := p.RestoreAgentProvider("failed-over-agent"); err != nil {
		t.Fatalf("seeding restore: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = withProjectAndUser(req, p, "po@test")
	w := httptest.NewRecorder()
	s.handleGetFailoverReport(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d, body: %s", w.Code, w.Body.String())
	}
	var report reports.FailoverReport
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(report.PerAgent) != 1 || report.PerAgent[0].Agent != "failed-over-agent" || report.PerAgent[0].FailoverCount != 1 || report.PerAgent[0].RestoreCount != 1 {
		t.Fatalf("unexpected per-agent report: %+v", report.PerAgent)
	}
	if len(report.PerProvider) != 1 || report.PerProvider[0].Provider != "anthropic-cloud" || report.PerProvider[0].FailoverCount != 1 {
		t.Fatalf("unexpected per-provider report: %+v", report.PerProvider)
	}
}

func TestParseSinceDuration(t *testing.T) {
	valid := []struct {
		in   string
		want time.Duration
	}{
		{"7d", 7 * 24 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
		{"24h", 24 * time.Hour},
		{"30m", 30 * time.Minute},
	}
	for _, tc := range valid {
		got, err := parseSinceDuration(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseSinceDuration(%q) = (%v, %v), want (%v, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "0d", "-5d", "abc", "0h", "-1h", "7x"} {
		if _, err := parseSinceDuration(bad); err == nil {
			t.Errorf("parseSinceDuration(%q) succeeded, want error", bad)
		}
	}
}

func TestHandleGetAgentUsageReport_Since(t *testing.T) {
	p, cleanup := newTestProjectWithGit(t)
	defer cleanup()
	s := &Server{}

	req := httptest.NewRequest(http.MethodGet, "/api/p/test/reports/agent-usage?since=7d", nil)
	req = withProjectAndUser(req, p, "admin@test")
	w := httptest.NewRecorder()
	s.handleGetAgentUsageReport(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid since=7d status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	reqBad := httptest.NewRequest(http.MethodGet, "/api/p/test/reports/agent-usage?since=bogus", nil)
	reqBad = withProjectAndUser(reqBad, p, "admin@test")
	wBad := httptest.NewRecorder()
	s.handleGetAgentUsageReport(wBad, reqBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid since status = %d, want 400; body: %s", wBad.Code, wBad.Body.String())
	}
}
