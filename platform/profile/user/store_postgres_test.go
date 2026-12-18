// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package user

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

var now = time.Now()

func setupPostgresStore(t *testing.T) (*postgresStore, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	if err != nil {
		t.Fatalf("failed to open sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return &postgresStore{db: db}, mock
}

// exactly matches statement and nothing else; sqlmock collapses runs of whitespace in both.
func exactly(statement string) string {
	return "^" + regexp.QuoteMeta(statement) + "$"
}

var (
	selectUser      = exactly(`SELECT id, idp_user_id, email, phone_number, ou_id, ou_handle, data, created_at, updated_at FROM user_records WHERE id = $1`)
	selectIDP       = exactly(`SELECT id, email, phone_number, ou_id, ou_handle FROM user_records WHERE idp_user_id = $1`)
	insertUser      = exactly(`INSERT INTO user_records (id, idp_user_id, email, phone_number, ou_id, ou_handle, data, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, now(), now()) ON CONFLICT (idp_user_id) DO NOTHING`)
	updateIdentity  = exactly(`UPDATE user_records SET email = $1, phone_number = $2, ou_id = $3, ou_handle = $4, updated_at = now() WHERE id = $5`)
	updateData      = exactly(`UPDATE user_records SET data = $1, updated_at = now() WHERE id = $2`)
	userColumns     = []string{"id", "idp_user_id", "email", "phone_number", "ou_id", "ou_handle", "data", "created_at", "updated_at"}
	identityColumns = []string{"id", "email", "phone_number", "ou_id", "ou_handle"}
	errDB           = errors.New("connection reset")
)

func expectMet(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// --- Get ---

func TestPostgresStore_Get(t *testing.T) {
	st, mock := setupPostgresStore(t)
	created := now.Add(-time.Hour)
	mock.ExpectQuery(selectUser).WithArgs("user-123").WillReturnRows(sqlmock.NewRows(userColumns).
		AddRow("user-123", "idp-123", "user@example.com", "+61400111222", "OU-001", "ou-001", []byte(`{"k":"v"}`), created, now))

	record, err := st.Get(context.Background(), "user-123")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if record.ID != "user-123" || record.IDPUserID != "idp-123" || record.Email != "user@example.com" ||
		record.PhoneNumber != "+61400111222" || record.OUID != "OU-001" || record.OUHandle != "ou-001" ||
		string(record.Data) != `{"k":"v"}` || !record.CreatedAt.Equal(created) || !record.UpdatedAt.Equal(now) {
		t.Fatalf("unexpected record: %#v", record)
	}
	expectMet(t, mock)
}

func TestPostgresStore_Get_NullColumnsReadAsZero(t *testing.T) {
	st, mock := setupPostgresStore(t)
	mock.ExpectQuery(selectUser).WithArgs("user-123").WillReturnRows(sqlmock.NewRows(userColumns).
		AddRow("user-123", "idp-123", "user@example.com", nil, "OU-001", "ou-001", []byte(`{}`), nil, nil))

	record, err := st.Get(context.Background(), "user-123")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if record.PhoneNumber != "" || !record.CreatedAt.IsZero() || !record.UpdatedAt.IsZero() {
		t.Fatalf("expected zero values for NULL columns, got %#v", record)
	}
	expectMet(t, mock)
}

func TestPostgresStore_Get_NotFound(t *testing.T) {
	st, mock := setupPostgresStore(t)
	mock.ExpectQuery(selectUser).WithArgs("missing").WillReturnRows(sqlmock.NewRows(userColumns))

	if _, err := st.Get(context.Background(), "missing"); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("expected ErrUserNotFound, got %v", err)
	}
	expectMet(t, mock)
}

func TestPostgresStore_Get_Errors(t *testing.T) {
	tests := []struct {
		name   string
		expect func(sqlmock.Sqlmock)
	}{
		{name: "query", expect: func(m sqlmock.Sqlmock) {
			m.ExpectQuery(selectUser).WithArgs("user-123").WillReturnError(errDB)
		}},
		{name: "scan", expect: func(m sqlmock.Sqlmock) {
			m.ExpectQuery(selectUser).WithArgs("user-123").WillReturnRows(sqlmock.NewRows(userColumns).
				AddRow("user-123", "idp-123", "user@example.com", "", "OU-001", "ou-001", []byte(`{}`), "not a time", now))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, mock := setupPostgresStore(t)
			tt.expect(mock)
			_, err := st.Get(context.Background(), "user-123")
			if err == nil || errors.Is(err, ErrUserNotFound) || !strings.Contains(err.Error(), "database query failed") {
				t.Fatalf("expected a wrapped database error, got %v", err)
			}
			expectMet(t, mock)
		})
	}
}

// --- FindByIDPUserID ---

func TestPostgresStore_FindByIDPUserID(t *testing.T) {
	tests := []struct {
		name      string
		phone     any
		wantPhone string
	}{
		{name: "phone number", phone: "+61400111222", wantPhone: "+61400111222"},
		{name: "NULL phone number", phone: nil, wantPhone: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, mock := setupPostgresStore(t)
			mock.ExpectQuery(selectIDP).WithArgs("idp-123").WillReturnRows(sqlmock.NewRows(identityColumns).
				AddRow("user-123", "user@example.com", tt.phone, "OU-001", "ou-001"))

			record, found, err := st.FindByIDPUserID(context.Background(), "idp-123")
			if err != nil || !found {
				t.Fatalf("expected a record, got %v, %v", found, err)
			}
			want := Record{ID: "user-123", IDPUserID: "idp-123", Email: "user@example.com", PhoneNumber: tt.wantPhone,
				OUID: "OU-001", OUHandle: "ou-001"}
			if !reflect.DeepEqual(*record, want) {
				t.Fatalf("got %#v, want %#v", *record, want)
			}
			expectMet(t, mock)
		})
	}
}

func TestPostgresStore_FindByIDPUserID_NotFound(t *testing.T) {
	st, mock := setupPostgresStore(t)
	mock.ExpectQuery(selectIDP).WithArgs("idp-123").WillReturnRows(sqlmock.NewRows(identityColumns))

	record, found, err := st.FindByIDPUserID(context.Background(), "idp-123")
	if err != nil || found || record != nil {
		t.Fatalf("expected nil, false, nil; got %#v, %v, %v", record, found, err)
	}
	expectMet(t, mock)
}

func TestPostgresStore_FindByIDPUserID_Errors(t *testing.T) {
	tests := []struct {
		name   string
		expect func(sqlmock.Sqlmock)
	}{
		{name: "query", expect: func(m sqlmock.Sqlmock) {
			m.ExpectQuery(selectIDP).WithArgs("idp-123").WillReturnError(errDB)
		}},
		{name: "scan", expect: func(m sqlmock.Sqlmock) {
			m.ExpectQuery(selectIDP).WithArgs("idp-123").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("user-123"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, mock := setupPostgresStore(t)
			tt.expect(mock)
			record, found, err := st.FindByIDPUserID(context.Background(), "idp-123")
			if err == nil || found || record != nil || !strings.Contains(err.Error(), "database query failed") {
				t.Fatalf("expected a wrapped database error, got %#v, %v, %v", record, found, err)
			}
			expectMet(t, mock)
		})
	}
}

// --- InsertIfAbsent ---

func newRecord() *Record {
	return &Record{
		ID: "user-123", IDPUserID: "idp-123", Email: "user@example.com", PhoneNumber: "+61400111222",
		OUID: "OU-001", OUHandle: "ou-001", Data: []byte(`{"k":"v"}`),
	}
}

func TestPostgresStore_InsertIfAbsent(t *testing.T) {
	tests := []struct {
		name     string
		affected int64
		want     bool
	}{
		{name: "inserted", affected: 1, want: true},
		{name: "user exists", affected: 0, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, mock := setupPostgresStore(t)
			mock.ExpectExec(insertUser).
				WithArgs("user-123", "idp-123", "user@example.com", "+61400111222", "OU-001", "ou-001", []byte(`{"k":"v"}`)).
				WillReturnResult(sqlmock.NewResult(0, tt.affected))

			inserted, err := st.InsertIfAbsent(context.Background(), newRecord())
			if err != nil || inserted != tt.want {
				t.Fatalf("expected %v, nil; got %v, %v", tt.want, inserted, err)
			}
			expectMet(t, mock)
		})
	}
}

func TestPostgresStore_InsertIfAbsent_Errors(t *testing.T) {
	tests := []struct {
		name   string
		result func(*sqlmock.ExpectedExec)
	}{
		{name: "exec", result: func(e *sqlmock.ExpectedExec) { e.WillReturnError(errDB) }},
		{name: "rows affected", result: func(e *sqlmock.ExpectedExec) { e.WillReturnResult(sqlmock.NewErrorResult(errDB)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, mock := setupPostgresStore(t)
			tt.result(mock.ExpectExec(insertUser).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()))

			inserted, err := st.InsertIfAbsent(context.Background(), newRecord())
			if !errors.Is(err, errDB) || inserted || !strings.Contains(err.Error(), "database insert failed") {
				t.Fatalf("expected false and a wrapped database error, got %v, %v", inserted, err)
			}
			expectMet(t, mock)
		})
	}
}

// --- UpdateIdentity ---

func TestPostgresStore_UpdateIdentity(t *testing.T) {
	st, mock := setupPostgresStore(t)
	mock.ExpectExec(updateIdentity).WithArgs("user@example.com", "+61400111222", "OU-002", "ou-002", "user-123").
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := st.UpdateIdentity(context.Background(), "user-123", "user@example.com", "+61400111222", "OU-002", "ou-002")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	expectMet(t, mock)
}

func TestPostgresStore_UpdateIdentity_NotFound(t *testing.T) {
	st, mock := setupPostgresStore(t)
	mock.ExpectExec(updateIdentity).WithArgs("user@example.com", "", "OU-002", "ou-002", "missing").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err := st.UpdateIdentity(context.Background(), "missing", "user@example.com", "", "OU-002", "ou-002")
	if !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("expected ErrUserNotFound, got %v", err)
	}
	expectMet(t, mock)
}

func TestPostgresStore_UpdateIdentity_Errors(t *testing.T) {
	tests := []struct {
		name   string
		result func(*sqlmock.ExpectedExec)
	}{
		{name: "exec", result: func(e *sqlmock.ExpectedExec) { e.WillReturnError(errDB) }},
		{name: "rows affected", result: func(e *sqlmock.ExpectedExec) { e.WillReturnResult(sqlmock.NewErrorResult(errDB)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, mock := setupPostgresStore(t)
			tt.result(mock.ExpectExec(updateIdentity).WithArgs("user@example.com", "", "OU-002", "ou-002", "user-123"))

			err := st.UpdateIdentity(context.Background(), "user-123", "user@example.com", "", "OU-002", "ou-002")
			if !errors.Is(err, errDB) || !strings.Contains(err.Error(), "database update failed") {
				t.Fatalf("expected a wrapped database error, got %v", err)
			}
			expectMet(t, mock)
		})
	}
}

// --- UpdateData ---

func TestPostgresStore_UpdateData(t *testing.T) {
	st, mock := setupPostgresStore(t)
	mock.ExpectExec(updateData).WithArgs([]byte(`{"k":"v"}`), "user-123").WillReturnResult(sqlmock.NewResult(0, 1))

	if err := st.UpdateData(context.Background(), "user-123", []byte(`{"k":"v"}`)); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	expectMet(t, mock)
}

func TestPostgresStore_UpdateData_NotFound(t *testing.T) {
	st, mock := setupPostgresStore(t)
	mock.ExpectExec(updateData).WithArgs([]byte(`{}`), "missing").WillReturnResult(sqlmock.NewResult(0, 0))

	if err := st.UpdateData(context.Background(), "missing", []byte(`{}`)); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("expected ErrUserNotFound, got %v", err)
	}
	expectMet(t, mock)
}

func TestPostgresStore_UpdateData_Errors(t *testing.T) {
	tests := []struct {
		name   string
		result func(*sqlmock.ExpectedExec)
	}{
		{name: "exec", result: func(e *sqlmock.ExpectedExec) { e.WillReturnError(errDB) }},
		{name: "rows affected", result: func(e *sqlmock.ExpectedExec) { e.WillReturnResult(sqlmock.NewErrorResult(errDB)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, mock := setupPostgresStore(t)
			tt.result(mock.ExpectExec(updateData).WithArgs([]byte(`{}`), "user-123"))

			err := st.UpdateData(context.Background(), "user-123", []byte(`{}`))
			if !errors.Is(err, errDB) || !strings.Contains(err.Error(), "database update failed") {
				t.Fatalf("expected a wrapped database error, got %v", err)
			}
			expectMet(t, mock)
		})
	}
}

// --- Ping ---

func TestPostgresStore_Ping(t *testing.T) {
	st, mock := setupPostgresStore(t)
	mock.ExpectPing()
	if err := st.Ping(context.Background()); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	mock.ExpectPing().WillReturnError(errDB)
	if err := st.Ping(context.Background()); !errors.Is(err, errDB) {
		t.Fatalf("expected the database error, got %v", err)
	}
	expectMet(t, mock)
}
