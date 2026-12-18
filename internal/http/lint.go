// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"net/http"

	"github.com/kaos-control/kaos-control/internal/lint"
)

// handleLintProject handles GET /api/p/{project}/lint (FR-7).
// Read-only; available to any authenticated user.
func (s *Server) handleLintProject(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}

	report, err := lint.Run(p)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("lint_error", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// handleLintFixProject handles POST /api/p/{project}/lint/fix (FR-8).
// Role-gated to product-owner (admin) because it may relocate artifacts and
// patch lifecycle/config.yaml.
func (s *Server) handleLintFixProject(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}
	if !requireRole(w, r, p, RolesAdminOnly...) {
		return
	}

	report, err := lint.Fix(p)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("lint_fix_error", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, report)
}
