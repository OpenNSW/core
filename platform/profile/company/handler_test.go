// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// stubService is a minimal Service stub for handler tests. It captures the filter passed
// into ListCompanies so tests can assert query-param parsing.
type stubService struct {
	listResult *ListResult
	listErr    error
	lastFilter ListFilter
	writeErr   error
	written    *Record
	updatedID  string
	fields     *CompanyFieldsUpdate
	stored     *Record
	getErr     error
}

func (s *stubService) GetCompanyByID(_ context.Context, _ string) (*Record, error) {
	return s.stored, s.getErr
}
func (s *stubService) GetCompanyByOUHandle(_ context.Context, _ string) (*Record, error) {
	return nil, nil
}
func (s *stubService) UpdateCompany(_ context.Context, _ string, _ map[string]any) error { return nil }
func (s *stubService) UpdateCompanyFields(_ context.Context, id string, fields CompanyFieldsUpdate) error {
	s.updatedID = id
	s.fields = &fields
	return s.writeErr
}
func (s *stubService) ReplaceCompanyData(_ context.Context, _ string, _ json.RawMessage) error {
	return nil
}
func (s *stubService) Health(_ context.Context) error { return nil }
func (s *stubService) CreateCompany(_ context.Context, record *Record) error {
	return s.write(record)
}
func (s *stubService) UpsertCompany(_ context.Context, record *Record) error {
	return s.write(record)
}

// write records what it was asked to write and, on success, stamps it as the store would.
func (s *stubService) write(record *Record) error {
	s.written = record
	if s.writeErr != nil {
		return s.writeErr
	}
	record.CreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	record.UpdatedAt = record.CreatedAt
	return nil
}
func (s *stubService) ListCompanies(_ context.Context, filter ListFilter) (*ListResult, error) {
	s.lastFilter = filter
	return s.listResult, s.listErr
}

func emptyResult() *ListResult {
	return &ListResult{Items: []Summary{}, Total: 0, Offset: 0, Limit: 50}
}

func TestHandler_HandleGetCompanies_Success(t *testing.T) { //nolint:gocyclo
	result := &ListResult{
		Items: []Summary{
			{ID: "co-1", Name: "Acme", Roles: Roles{"role-a"}},
			{ID: "co-2", Name: "Beta"},
		},
		Total:  2,
		Offset: 0,
		Limit:  50,
	}
	stub := &stubService{listResult: result}
	h := NewHandler(stub)

	req := httptest.NewRequest(http.MethodGet, "/companies", nil)
	w := httptest.NewRecorder()
	h.HandleGetCompanies(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected application/json, got %s", ct)
	}
	var got ListResult
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if got.Total != 2 || got.Offset != 0 || got.Limit != 50 {
		t.Fatalf("unexpected envelope: %+v", got)
	}
	if len(got.Items) != 2 || got.Items[0].ID != "co-1" || got.Items[1].ID != "co-2" {
		t.Fatalf("unexpected items: %+v", got.Items)
	}
	if !slices.Equal(got.Items[0].Roles, Roles{"role-a"}) || got.Items[0].Name != "Acme" {
		t.Fatalf("unexpected first item: %+v", got.Items[0])
	}
	if stub.lastFilter.Role != nil || stub.lastFilter.Name != nil {
		t.Fatalf("expected empty filter, got %+v", stub.lastFilter)
	}

	// Verify the response shape carries only Summary fields (ouHandle/data/createdAt/updatedAt
	// dropped). Decode into a generic map to assert key presence.
	w2 := httptest.NewRecorder()
	h.HandleGetCompanies(w2, httptest.NewRequest(http.MethodGet, "/companies", nil))
	var rawEnv struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.NewDecoder(w2.Body).Decode(&rawEnv); err != nil {
		t.Fatalf("failed to decode raw envelope: %v", err)
	}
	if len(rawEnv.Items) != 2 {
		t.Fatalf("expected 2 items in raw envelope, got %d", len(rawEnv.Items))
	}
	for i, item := range rawEnv.Items {
		for _, leaked := range []string{"ouHandle", "data", "createdAt", "updatedAt"} {
			if _, ok := item[leaked]; ok {
				t.Errorf("item %d leaks %q: %+v", i, leaked, item)
			}
		}
		for _, required := range []string{"id", "name", "roles"} {
			if _, ok := item[required]; !ok {
				t.Errorf("item %d missing %q: %+v", i, required, item)
			}
		}
	}
	// A company with no roles lists them as an empty array, not null.
	if roles, ok := rawEnv.Items[1]["roles"].([]any); !ok || len(roles) != 0 {
		t.Errorf("expected roles [] for a company with none, got %#v", rawEnv.Items[1]["roles"])
	}
}

func TestHandler_HandleGetCompanies_RoleFilter(t *testing.T) {
	stub := &stubService{listResult: emptyResult()}
	h := NewHandler(stub)

	req := httptest.NewRequest(http.MethodGet, "/companies?role=role-a", nil)
	w := httptest.NewRecorder()
	h.HandleGetCompanies(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if stub.lastFilter.Role == nil || *stub.lastFilter.Role != "role-a" {
		t.Fatalf("expected Role=role-a, got %+v", stub.lastFilter.Role)
	}
}

func TestHandler_HandleGetCompanies_EmptyRoleIsNoFilter(t *testing.T) {
	stub := &stubService{listResult: emptyResult()}
	h := NewHandler(stub)

	req := httptest.NewRequest(http.MethodGet, "/companies?role=", nil)
	w := httptest.NewRecorder()
	h.HandleGetCompanies(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if stub.lastFilter.Role != nil {
		t.Fatalf("expected no role filter, got %q", *stub.lastFilter.Role)
	}
}

func TestHandler_HandleGetCompanies_NameFilter(t *testing.T) {
	stub := &stubService{listResult: emptyResult()}
	h := NewHandler(stub)

	req := httptest.NewRequest(http.MethodGet, "/companies?name=acme", nil)
	w := httptest.NewRecorder()
	h.HandleGetCompanies(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if stub.lastFilter.Name == nil || *stub.lastFilter.Name != "acme" {
		t.Fatalf("expected Name=acme, got %+v", stub.lastFilter.Name)
	}
}

func TestHandler_HandleGetCompanies_CombinedFilter(t *testing.T) {
	stub := &stubService{listResult: emptyResult()}
	h := NewHandler(stub)

	req := httptest.NewRequest(http.MethodGet, "/companies?role=role-a&name=acme", nil)
	w := httptest.NewRecorder()
	h.HandleGetCompanies(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if stub.lastFilter.Role == nil || *stub.lastFilter.Role != "role-a" {
		t.Fatalf("expected Role=role-a, got %+v", stub.lastFilter.Role)
	}
	if stub.lastFilter.Name == nil || *stub.lastFilter.Name != "acme" {
		t.Fatalf("expected Name=acme, got %+v", stub.lastFilter.Name)
	}
}

func TestHandler_HandleGetCompanies_PaginationParams(t *testing.T) {
	stub := &stubService{listResult: emptyResult()}
	h := NewHandler(stub)

	req := httptest.NewRequest(http.MethodGet, "/companies?offset=10&limit=25", nil)
	w := httptest.NewRecorder()
	h.HandleGetCompanies(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	ten, twentyfive := 10, 25
	if stub.lastFilter.Offset == nil || *stub.lastFilter.Offset != ten {
		t.Fatalf("expected Offset=10, got %+v", stub.lastFilter.Offset)
	}
	if stub.lastFilter.Limit == nil || *stub.lastFilter.Limit != twentyfive {
		t.Fatalf("expected Limit=25, got %+v", stub.lastFilter.Limit)
	}
}

func TestHandler_HandleGetCompanies_InvalidPagination(t *testing.T) {
	stub := &stubService{listResult: emptyResult()}
	h := NewHandler(stub)

	req := httptest.NewRequest(http.MethodGet, "/companies?limit=notanint", nil)
	w := httptest.NewRecorder()
	h.HandleGetCompanies(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestHandler_HandleGetCompanies_ServiceError(t *testing.T) {
	h := NewHandler(&stubService{listErr: errors.New("database down")})

	req := httptest.NewRequest(http.MethodGet, "/companies", nil)
	w := httptest.NewRecorder()
	h.HandleGetCompanies(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", w.Code)
	}
}

type errorWriter struct{ header http.Header }

func (e *errorWriter) Header() http.Header       { return e.header }
func (e *errorWriter) Write([]byte) (int, error) { return 0, errors.New("write error") }
func (e *errorWriter) WriteHeader(int)           {}

func TestHandler_HandleGetCompanies_EncodeError(t *testing.T) {
	h := NewHandler(&stubService{listResult: &ListResult{Items: []Summary{{ID: "c-1"}}}})
	req := httptest.NewRequest(http.MethodGet, "/companies", nil)
	h.HandleGetCompanies(&errorWriter{header: http.Header{}}, req)
}

func doCreateCompany(h *Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/admin/companies", strings.NewReader(body))
	w := httptest.NewRecorder()
	h.HandleCreateCompany(w, req)
	return w
}

func doUpdateCompany(h *Handler, id, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, "/admin/companies/"+id, strings.NewReader(body))
	req.SetPathValue("id", id)
	w := httptest.NewRecorder()
	h.HandleUpdateCompany(w, req)
	return w
}

func decodeRecord(t *testing.T, w *httptest.ResponseRecorder) Record {
	t.Helper()
	var got Record
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	return got
}

func TestHandler_HandleCreateCompany_Success(t *testing.T) {
	stub := &stubService{}
	w := doCreateCompany(NewHandler(stub), `{"id":"co-1","name":"ACME","ouHandle":" acme ","roles":["role-a"],"data":{"k":"v"}}`)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body)
	}
	if got := stub.written; got.ID != "co-1" || got.Name != "ACME" || got.OUHandle != "acme" ||
		!slices.Equal(got.Roles, Roles{"role-a"}) || string(got.Data) != `{"k":"v"}` {
		t.Fatalf("unexpected record passed to the service: %+v", got)
	}
	got := decodeRecord(t, w)
	if got.ID != "co-1" || got.OUHandle != "acme" || string(got.Data) != `{"k":"v"}` || got.CreatedAt.IsZero() {
		t.Fatalf("expected the stored record in the response, got %+v", got)
	}
}

func TestHandler_HandleCreateCompany_OUHandleRequired(t *testing.T) {
	for name, body := range map[string]string{
		"missing": `{"id":"co-1","name":"ACME"}`,
		"blank":   `{"id":"co-1","name":"ACME","ouHandle":"  "}`,
	} {
		t.Run(name, func(t *testing.T) {
			stub := &stubService{}
			if w := doCreateCompany(NewHandler(stub), body); w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", w.Code)
			}
			if stub.written != nil {
				t.Fatalf("expected the service not to be called, got %+v", stub.written)
			}
		})
	}
}

func TestHandler_HandleUpdateCompany_OnlyGivenFields(t *testing.T) {
	stored := &Record{ID: "co-1", Name: "ACME Ltd", OUHandle: "acme", Roles: Roles{"role-a"}, Data: []byte(`{}`)}
	stub := &stubService{stored: stored}
	w := doUpdateCompany(NewHandler(stub), "co-1", `{"name":"ACME Ltd"}`)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body)
	}
	if stub.updatedID != "co-1" {
		t.Fatalf("expected the path id passed to the service, got %q", stub.updatedID)
	}
	f := stub.fields
	if f.Name == nil || *f.Name != "ACME Ltd" || f.OUHandle != nil || f.Roles != nil || f.Data != nil {
		t.Fatalf("expected only the name to change, got %+v", f)
	}
	if got := decodeRecord(t, w); got.ID != "co-1" || got.Name != "ACME Ltd" || got.OUHandle != "acme" {
		t.Fatalf("expected the stored record in the response, got %+v", got)
	}
}

func TestHandler_HandleUpdateCompany_AllFields(t *testing.T) {
	stub := &stubService{stored: &Record{ID: "co-1"}}
	w := doUpdateCompany(NewHandler(stub), "co-1", `{"name":"ACME","ouHandle":"acme-ou","roles":[],"data":{"k":"v"}}`)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body)
	}
	f := stub.fields
	if *f.Name != "ACME" || *f.OUHandle != "acme-ou" || f.Roles == nil || len(*f.Roles) != 0 || string(f.Data) != `{"k":"v"}` {
		t.Fatalf("expected every field passed on, an empty roles list included, got %+v", f)
	}
}

func TestHandler_HandleUpdateCompany_NotFoundAfterEmptyUpdate(t *testing.T) {
	stub := &stubService{getErr: ErrCompanyNotFound}
	if w := doUpdateCompany(NewHandler(stub), "co-9", `{}`); w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestHandler_CompanyWrites_BadRequestBody(t *testing.T) {
	for name, body := range map[string]string{
		"malformed json": `{"name":`,
		"empty body":     ``,
		"unknown field":  `{"name":"ACME","hasCha":true}`,
		"trailing data":  `{"name":"ACME"} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			stub := &stubService{}
			h := NewHandler(stub)
			if w := doCreateCompany(h, body); w.Code != http.StatusBadRequest {
				t.Errorf("create: expected 400, got %d", w.Code)
			}
			if w := doUpdateCompany(h, "co-1", body); w.Code != http.StatusBadRequest {
				t.Errorf("update: expected 400, got %d", w.Code)
			}
			if stub.written != nil || stub.fields != nil {
				t.Errorf("expected the service not to be called")
			}
		})
	}
}

func TestHandler_HandleUpdateCompany_IDInBodyRefused(t *testing.T) {
	stub := &stubService{}
	if w := doUpdateCompany(NewHandler(stub), "co-1", `{"id":"co-2","name":"ACME"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
	if stub.fields != nil {
		t.Fatalf("expected the service not to be called, got %+v", stub.fields)
	}
}

func TestHandler_CompanyWrites_ServiceErrors(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{ErrInvalidCompanyID, http.StatusBadRequest},
		{ErrInvalidCompanyData, http.StatusBadRequest},
		{ErrBlankRole, http.StatusBadRequest},
		{ErrCompanyNotFound, http.StatusNotFound},
		{ErrCompanyConflict, http.StatusConflict},
		{ErrOUHandleConflict, http.StatusConflict},
		{errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			h := NewHandler(&stubService{writeErr: tt.err})
			if w := doCreateCompany(h, `{"id":"co-1","name":"ACME","ouHandle":"acme"}`); w.Code != tt.want {
				t.Errorf("create: expected %d, got %d", tt.want, w.Code)
			}
			if w := doUpdateCompany(h, "co-1", `{"name":"ACME"}`); w.Code != tt.want {
				t.Errorf("update: expected %d, got %d", tt.want, w.Code)
			}
		})
	}
}
