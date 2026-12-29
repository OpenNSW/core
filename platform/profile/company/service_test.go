// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// fakeStore is an in-memory store that records what it was asked. err, when set, is what
// every method returns.
type fakeStore struct {
	records   map[string]*Record
	listQuery listQuery
	items     []Summary
	total     int64
	merged    []byte
	fields    *CompanyFieldsUpdate
	written   *Record
	calls     int
	err       error
}

func newFakeStore() *fakeStore {
	return &fakeStore{records: map[string]*Record{"co-1": {ID: "co-1", OUHandle: "acme"}}}
}

func (f *fakeStore) find(match func(*Record) bool) (*Record, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	for _, r := range f.records {
		if match(r) {
			return r, nil
		}
	}
	return nil, ErrCompanyNotFound
}

func (f *fakeStore) Get(_ context.Context, id string) (*Record, error) {
	return f.find(func(r *Record) bool { return r.ID == id })
}

func (f *fakeStore) GetByOUHandle(_ context.Context, ouHandle string) (*Record, error) {
	return f.find(func(r *Record) bool { return r.OUHandle == ouHandle })
}

func (f *fakeStore) List(_ context.Context, query listQuery) ([]Summary, int64, error) {
	f.calls++
	f.listQuery = query
	return f.items, f.total, f.err
}

func (f *fakeStore) MergeData(_ context.Context, _ string, data []byte) error {
	f.calls++
	f.merged = data
	return f.err
}

func (f *fakeStore) UpdateFields(_ context.Context, _ string, fields CompanyFieldsUpdate) error {
	f.calls++
	f.fields = &fields
	return f.err
}

func (f *fakeStore) Insert(_ context.Context, record *Record) error {
	f.calls++
	f.written = record
	return f.err
}

func (f *fakeStore) Upsert(_ context.Context, record *Record) error {
	f.calls++
	f.written = record
	return f.err
}

func (f *fakeStore) Ping(context.Context) error { return f.err }

var errStore = errors.New("store failed")

func strPtr(s string) *string { return &s }

func intPtr(i int) *int { return &i }

func TestNewService_WiresPostgresStore(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	if err != nil {
		t.Fatalf("failed to open sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	mock.ExpectPing()
	if err := NewService(db).Health(context.Background()); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	expectMet(t, mock)
}

func TestService_InvalidIDNeverReachesTheStore(t *testing.T) {
	st := newFakeStore()
	svc := newService(st)
	ctx := context.Background()
	checks := map[string]error{}
	_, checks["GetCompanyByID"] = svc.GetCompanyByID(ctx, "")
	_, checks["GetCompanyByOUHandle"] = svc.GetCompanyByOUHandle(ctx, "")
	checks["UpdateCompany"] = svc.UpdateCompany(ctx, "", map[string]any{"k": "v"})
	checks["UpdateCompanyFields"] = svc.UpdateCompanyFields(ctx, "", CompanyFieldsUpdate{Name: strPtr("X")})
	checks["ReplaceCompanyData"] = svc.ReplaceCompanyData(ctx, "", []byte(`{}`))
	checks["UpsertCompany"] = svc.UpsertCompany(ctx, &Record{Name: "ACME"})
	checks["CreateCompany"] = svc.CreateCompany(ctx, &Record{Name: "ACME"})
	checks["CreateCompany blank"] = svc.CreateCompany(ctx, &Record{ID: "  ", Name: "ACME"})
	for name, err := range checks {
		if !errors.Is(err, ErrInvalidCompanyID) {
			t.Errorf("%s: expected ErrInvalidCompanyID, got %v", name, err)
		}
	}
	if st.calls != 0 {
		t.Errorf("expected no store calls, got %d", st.calls)
	}
}

func TestService_GetCompany(t *testing.T) {
	st := newFakeStore()
	svc := newService(st)
	ctx := context.Background()

	if r, err := svc.GetCompanyByID(ctx, "co-1"); err != nil || r.ID != "co-1" {
		t.Fatalf("by ID: got %+v, %v", r, err)
	}
	if r, err := svc.GetCompanyByOUHandle(ctx, "acme"); err != nil || r.ID != "co-1" {
		t.Fatalf("by OU handle: got %+v, %v", r, err)
	}
	if _, err := svc.GetCompanyByID(ctx, "missing"); !errors.Is(err, ErrCompanyNotFound) {
		t.Errorf("expected ErrCompanyNotFound, got %v", err)
	}
	st.err = errStore
	if _, err := svc.GetCompanyByOUHandle(ctx, "acme"); !errors.Is(err, errStore) {
		t.Errorf("expected the store's error, got %v", err)
	}
}

func TestService_ListCompanies(t *testing.T) {
	tests := []struct {
		name   string
		filter ListFilter
		want   listQuery
	}{
		{name: "defaults", want: listQuery{Offset: 0, Limit: 50}},
		{name: "trims role and name", filter: ListFilter{Role: strPtr(" role-a "), Name: strPtr(" acme ")}, want: listQuery{Role: "role-a", Name: "acme", Limit: 50}},
		{name: "blank role and name match all", filter: ListFilter{Role: strPtr("  "), Name: strPtr("   ")}, want: listQuery{Limit: 50}},
		{name: "page", filter: ListFilter{Offset: intPtr(10), Limit: intPtr(5)}, want: listQuery{Offset: 10, Limit: 5}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeStore()
			st.items = []Summary{{ID: "co-1"}}
			st.total = 7
			result, err := newService(st).ListCompanies(context.Background(), tt.filter)
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if st.listQuery != tt.want {
				t.Errorf("store asked for %+v, want %+v", st.listQuery, tt.want)
			}
			if result.Total != 7 || len(result.Items) != 1 || result.Offset != tt.want.Offset || result.Limit != tt.want.Limit {
				t.Errorf("unexpected page: %+v", result)
			}
		})
	}
}

func TestService_ListCompanies_StoreError(t *testing.T) {
	st := newFakeStore()
	st.err = errStore
	if _, err := newService(st).ListCompanies(context.Background(), ListFilter{}); !errors.Is(err, errStore) {
		t.Fatalf("expected the store's error, got %v", err)
	}
}

func TestService_UpdateCompany(t *testing.T) {
	st := newFakeStore()
	svc := newService(st)
	ctx := context.Background()

	if err := svc.UpdateCompany(ctx, "co-1", nil); err != nil || st.calls != 0 {
		t.Fatalf("expected empty data to do nothing, got %v after %d calls", err, st.calls)
	}
	if err := svc.UpdateCompany(ctx, "co-1", map[string]any{"bad": math.NaN()}); err == nil || st.calls != 0 {
		t.Fatalf("expected a marshal error before the store, got %v after %d calls", err, st.calls)
	}
	if err := svc.UpdateCompany(ctx, "co-1", map[string]any{"k": "v"}); err != nil || string(st.merged) != `{"k":"v"}` {
		t.Fatalf("expected {\"k\":\"v\"} merged, got %s, %v", st.merged, err)
	}
	st.err = ErrCompanyNotFound
	if err := svc.UpdateCompany(ctx, "co-1", map[string]any{"k": "v"}); !errors.Is(err, ErrCompanyNotFound) {
		t.Errorf("expected ErrCompanyNotFound, got %v", err)
	}
}

func TestService_UpdateCompanyFields_Refused(t *testing.T) {
	tests := []struct {
		name    string
		fields  CompanyFieldsUpdate
		wantErr error
	}{
		{name: "blank name", fields: CompanyFieldsUpdate{Name: strPtr("  ")}, wantErr: ErrInvalidCompanyData},
		{name: "blank OU handle", fields: CompanyFieldsUpdate{OUHandle: strPtr(" ")}, wantErr: ErrInvalidCompanyData},
		{name: "array data", fields: CompanyFieldsUpdate{Data: []byte(`[1]`)}, wantErr: ErrInvalidCompanyData},
		{name: "null data", fields: CompanyFieldsUpdate{Data: []byte(`null`)}, wantErr: ErrInvalidCompanyData},
		{name: "malformed data", fields: CompanyFieldsUpdate{Data: []byte(`{`)}, wantErr: ErrInvalidCompanyData},
		{name: "blank role", fields: CompanyFieldsUpdate{Roles: &[]string{"role-a", " "}}, wantErr: ErrBlankRole},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeStore()
			err := newService(st).UpdateCompanyFields(context.Background(), "co-1", tt.fields)
			if err == nil || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) || st.calls != 0 {
				t.Fatalf("expected a refusal before the store, got %v after %d calls", err, st.calls)
			}
		})
	}
}

func TestService_UpdateCompanyFields(t *testing.T) {
	st := newFakeStore()
	svc := newService(st)
	ctx := context.Background()

	if err := svc.UpdateCompanyFields(ctx, "co-1", CompanyFieldsUpdate{}); err != nil || st.calls != 0 {
		t.Fatalf("expected no fields to do nothing, got %v after %d calls", err, st.calls)
	}
	err := svc.UpdateCompanyFields(ctx, "co-1", CompanyFieldsUpdate{Name: strPtr("ACME"), Roles: &[]string{" role-a", "role-a", "role-b"}})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if *st.fields.Name != "ACME" || !slices.Equal(*st.fields.Roles, []string{"role-a", "role-b"}) {
		t.Errorf("expected cleaned-up roles, got %+v", *st.fields.Roles)
	}
	if err := svc.UpdateCompanyFields(ctx, "co-1", CompanyFieldsUpdate{Roles: &[]string{}}); err != nil || len(*st.fields.Roles) != 0 {
		t.Errorf("expected roles cleared, got %v, %v", *st.fields.Roles, err)
	}
	if err := svc.UpdateCompanyFields(ctx, "co-1", CompanyFieldsUpdate{Name: strPtr(" ACME "), OUHandle: strPtr(" acme ")}); err != nil ||
		*st.fields.Name != "ACME" || *st.fields.OUHandle != "acme" {
		t.Errorf("expected trimmed name and OU handle, got %+v, %v", st.fields, err)
	}
	if err := svc.UpdateCompanyFields(ctx, "co-1", CompanyFieldsUpdate{Data: []byte(`{"k":"v"}`)}); err != nil ||
		string(st.fields.Data) != `{"k":"v"}` || st.fields.Name != nil {
		t.Errorf("expected only the data passed on, got %+v, %v", st.fields, err)
	}
	st.err = ErrOUHandleConflict
	if err := svc.UpdateCompanyFields(ctx, "co-1", CompanyFieldsUpdate{OUHandle: strPtr("taken")}); !errors.Is(err, ErrOUHandleConflict) {
		t.Errorf("expected ErrOUHandleConflict, got %v", err)
	}
}

func TestService_ReplaceCompanyData(t *testing.T) {
	st := newFakeStore()
	svc := newService(st)
	ctx := context.Background()

	for _, bad := range []string{`not json`, `[1]`, `null`} {
		if err := svc.ReplaceCompanyData(ctx, "co-1", []byte(bad)); !errors.Is(err, ErrInvalidCompanyData) {
			t.Errorf("expected %s to be refused with ErrInvalidCompanyData, got %v", bad, err)
		}
	}
	if err := svc.ReplaceCompanyData(ctx, "", []byte(`{}`)); !errors.Is(err, ErrInvalidCompanyID) {
		t.Errorf("expected ErrInvalidCompanyID for an empty id, got %v", err)
	}
	if st.calls != 0 {
		t.Fatalf("expected refusals before the store, got %d calls", st.calls)
	}
	if err := svc.ReplaceCompanyData(ctx, "co-1", nil); err != nil || string(st.fields.Data) != `{}` {
		t.Fatalf("expected empty data to write {}, got %+v, %v", st.fields, err)
	}
	if err := svc.ReplaceCompanyData(ctx, "co-1", []byte(`{"k":"v"}`)); err != nil || string(st.fields.Data) != `{"k":"v"}` ||
		st.fields.Name != nil || st.fields.OUHandle != nil || st.fields.Roles != nil {
		t.Fatalf("expected only the data written, got %+v, %v", st.fields, err)
	}
	st.err = errStore
	if err := svc.ReplaceCompanyData(ctx, "co-1", []byte(`{}`)); !errors.Is(err, errStore) {
		t.Errorf("expected the store's error, got %v", err)
	}
}

// serviceWrites are the service's two writes of a whole record.
var serviceWrites = map[string]func(Service, *Record) error{
	"create": func(s Service, r *Record) error { return s.CreateCompany(context.Background(), r) },
	"upsert": func(s Service, r *Record) error { return s.UpsertCompany(context.Background(), r) },
}

func TestService_Writes(t *testing.T) {
	for name, write := range serviceWrites {
		t.Run(name+" fills defaults", func(t *testing.T) {
			st := newFakeStore()
			if err := write(newService(st), &Record{ID: "co-2", Name: "ACME"}); err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			got := st.written
			if got.OUHandle != "co-2" || string(got.Data) != `{}` || got.Roles == nil || len(got.Roles) != 0 {
				t.Errorf("expected OU handle, data and roles defaulted, got %+v", got)
			}
		})
		t.Run(name+" cleans up roles", func(t *testing.T) {
			st := newFakeStore()
			if err := write(newService(st), &Record{ID: "co-2", Name: "ACME", Roles: Roles{"role-a ", "role-b", "role-a"}}); err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if !slices.Equal(st.written.Roles, Roles{"role-a", "role-b"}) {
				t.Errorf("expected cleaned-up roles, got %v", st.written.Roles)
			}
		})
	}
}

func TestService_Writes_Input(t *testing.T) {
	for name, write := range serviceWrites {
		t.Run(name+" trims id and name", func(t *testing.T) {
			st := newFakeStore()
			if err := write(newService(st), &Record{ID: " co-2 ", Name: " ACME "}); err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got := st.written; got.ID != "co-2" || got.Name != "ACME" || got.OUHandle != "co-2" {
				t.Errorf("expected trimmed id and name, got %+v", got)
			}
		})
		t.Run(name+" trims OU handle", func(t *testing.T) {
			st := newFakeStore()
			if err := write(newService(st), &Record{ID: "co-2", Name: "ACME", OUHandle: " acme "}); err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got := st.written; got.OUHandle != "acme" {
				t.Errorf("expected a trimmed OU handle, got %q", got.OUHandle)
			}
		})
		t.Run(name+" blank OU handle is the id", func(t *testing.T) {
			st := newFakeStore()
			if err := write(newService(st), &Record{ID: "co-2", Name: "ACME", OUHandle: "  "}); err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got := st.written; got.OUHandle != "co-2" {
				t.Errorf("expected the id as OU handle, got %q", got.OUHandle)
			}
		})
		t.Run(name+" keeps given OU handle and data", func(t *testing.T) {
			st := newFakeStore()
			if err := write(newService(st), &Record{ID: "co-2", Name: "ACME", OUHandle: "acme-ou", Data: []byte(`{"k":"v"}`)}); err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got := st.written; got.OUHandle != "acme-ou" || string(got.Data) != `{"k":"v"}` {
				t.Errorf("expected the given OU handle and data, got %+v", got)
			}
		})
	}
}

func TestService_Writes_Errors(t *testing.T) {
	for name, write := range serviceWrites {
		t.Run(name+" refusals", func(t *testing.T) {
			st := newFakeStore()
			svc := newService(st)
			for _, blank := range []string{"", "   "} {
				if err := write(svc, &Record{ID: "co-2", Name: blank}); !errors.Is(err, ErrInvalidCompanyData) {
					t.Errorf("name %q: expected ErrInvalidCompanyData, got %v", blank, err)
				}
			}
			for _, data := range []string{`[1]`, `"x"`, `null`, `{`} {
				if err := write(svc, &Record{ID: "co-2", Name: "ACME", Data: []byte(data)}); !errors.Is(err, ErrInvalidCompanyData) {
					t.Errorf("data %s: expected ErrInvalidCompanyData, got %v", data, err)
				}
			}
			if err := write(svc, &Record{ID: "co-2", Name: "ACME", Roles: Roles{" "}}); !errors.Is(err, ErrBlankRole) {
				t.Errorf("expected ErrBlankRole, got %v", err)
			}
			if st.calls != 0 {
				t.Errorf("expected no store calls, got %d", st.calls)
			}
		})
		for _, storeErr := range []error{ErrOUHandleConflict, ErrCompanyConflict, errStore} {
			t.Run(name+" store error "+storeErr.Error(), func(t *testing.T) {
				st := newFakeStore()
				st.err = storeErr
				if err := write(newService(st), &Record{ID: "co-2", Name: "ACME"}); !errors.Is(err, storeErr) {
					t.Errorf("expected the store's error, got %v", err)
				}
			})
		}
	}
}

func TestService_Health(t *testing.T) {
	st := newFakeStore()
	svc := newService(st)
	if err := svc.Health(context.Background()); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	st.err = errStore
	if err := svc.Health(context.Background()); !errors.Is(err, errStore) {
		t.Errorf("expected the store's error, got %v", err)
	}
}
