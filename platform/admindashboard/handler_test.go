// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package admindashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OpenNSW/core/platform/authn"
)

type stubCounter struct {
	summary *Summary
	err     error
	since   time.Time
	called  bool
}

func (s *stubCounter) Summary(_ context.Context, since time.Time) (*Summary, error) {
	s.called = true
	s.since = since
	return s.summary, s.err
}

func get(t *testing.T, h *Handler, target string, signedIn bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if signedIn {
		req = req.WithContext(authn.ContextWithPrincipal(req.Context(), &authn.Principal{
			Kind:   authn.KindUser,
			UserID: "admin-1",
		}))
	}
	rec := httptest.NewRecorder()
	h.HandleGetSummary(rec, req)
	return rec
}

func TestHandleGetSummary_ReturnsTheCountersSummary(t *testing.T) {
	want := &Summary{
		Mode:         "tnsw",
		CreatedToday: CreatedToday{Count: 3, ByFlow: map[string]int64{"IMPORT": 2, "EXPORT": 1}},
		InProgress:   InProgress{Count: 5, FinishedToday: 1},
	}
	counter := &stubCounter{summary: want}

	rec := get(t, NewHandler(counter), "/summary?since=2026-12-03T00:00:00%2B05:30", true)

	require.Equal(t, http.StatusOK, rec.Code)
	var got Summary
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, *want, got)
	assert.True(t, counter.since.Equal(since), "since is passed through as given")
}

func TestHandleGetSummary_RequiresAPrincipal(t *testing.T) {
	counter := &stubCounter{}

	rec := get(t, NewHandler(counter), "/summary?since=2026-12-03T00:00:00Z", false)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.False(t, counter.called)
}

func TestHandleGetSummary_RequiresSince(t *testing.T) {
	for name, target := range map[string]string{
		"missing":     "/summary",
		"not RFC3339": "/summary?since=2026-12-03",
	} {
		t.Run(name, func(t *testing.T) {
			counter := &stubCounter{}

			rec := get(t, NewHandler(counter), target, true)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.False(t, counter.called)
		})
	}
}

func TestHandleGetSummary_CounterErrorIs500(t *testing.T) {
	rec := get(t, NewHandler(&stubCounter{err: errors.New("db down")}), "/summary?since=2026-12-03T00:00:00Z", true)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "db down", "the cause is logged, not returned")
}
