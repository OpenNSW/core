// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package admindashboard

import (
	"net/http"
	"time"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/platform/authn"
)

const (
	errUnauthorized  = "unauthorized"
	errSinceRequired = "since is required, as an RFC 3339 time (the start of the caller's day)"
)

// Handler serves the admin dashboard's summary.
type Handler struct {
	counter Counter
}

// NewHandler creates a Handler that reports what counter counts.
func NewHandler(counter Counter) *Handler {
	return &Handler{counter: counter}
}

// HandleGetSummary serves the dashboard's KPI tiles, for a request with the query parameter
// since=<RFC 3339>: the start of "today" in the caller's time zone.
//
// The host mounts it and gates it on its admin read scope. It returns counts only, not any
// case's contents, so it records no audit event.
func (h *Handler) HandleGetSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok := authn.FromContext(ctx); !ok {
		httputil.Error(w, r, http.StatusUnauthorized, errUnauthorized)
		return
	}
	since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since"))
	if err != nil {
		httputil.Error(w, r, http.StatusBadRequest, errSinceRequired)
		return
	}

	summary, err := h.counter.Summary(ctx, since)
	if err != nil {
		httputil.InternalServerError(w, r, "failed to build the admin dashboard", err)
		return
	}
	httputil.JSON(w, http.StatusOK, summary)
}
