// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kaos-control/kaos-control/internal/reports"
)

// parseSinceDuration parses relative window durations such as "7d", "2w",
// "24h", or "30m" into a positive time.Duration.
func parseSinceDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid day duration %q", raw)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	if strings.HasSuffix(s, "w") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "w"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid week duration %q", raw)
		}
		return time.Duration(n) * 7 * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}
	return d, nil
}

// handleGetAgentUsageReport aggregates agent_runs data and returns the
// summary + time-series analytics report.
// GET /api/p/:project/reports/agent-usage
func (s *Server) handleGetAgentUsageReport(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())

	now := time.Now().UTC()
	q := r.URL.Query()

	// Parse `to` first (default: now) so `?since=` is computed relative to `to`.
	to := now
	if raw := q.Get("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid to: "+err.Error()))
			return
		}
		to = t
	}

	// Parse `from` (explicit RFC3339 > relative `since` > default now-30d).
	from := now.AddDate(0, 0, -30)
	if raw := q.Get("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid from: "+err.Error()))
			return
		}
		from = t
	} else if sinceRaw := q.Get("since"); sinceRaw != "" {
		dur, err := parseSinceDuration(sinceRaw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid since: "+err.Error()))
			return
		}
		from = to.Add(-dur)
	}

	if to.Before(from) {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "to before from"))
		return
	}

	// Parse `bucket` (default: "day").
	bucket := q.Get("bucket")
	if bucket == "" {
		bucket = "day"
	}

	// Parse repeated `agent` query params.
	agents := q["agent"]

	// Parse repeated `status` query params.
	statuses := q["status"]

	// Parse `tz` (IANA timezone name; default UTC).
	loc := time.UTC
	if tz := q.Get("tz"); tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid tz"))
			return
		}
		loc = l
	}

	f := reports.AgentUsageFilter{
		From:     from,
		To:       to,
		Agents:   agents,
		Statuses: statuses,
		Bucket:   bucket,
		Loc:      loc,
	}

	report, err := reports.BuildAgentUsageReport(p.Idx, f)
	if err != nil {
		var badFilter reports.ErrBadFilter
		if errors.As(err, &badFilter) {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", badFilter.Msg))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}

	writeJSON(w, http.StatusOK, report)
}

// handleGetFailoverReport aggregates operations.yaml failover history into
// per-agent/per-provider failover counts, time on secondary, and
// time-to-restore (agent-switchover-and-failover FR-10.2).
// GET /api/p/:project/reports/failover
func (s *Server) handleGetFailoverReport(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	report := reports.FailoverUsage(p.Operations().HistorySnapshot(), time.Now())
	writeJSON(w, http.StatusOK, report)
}
