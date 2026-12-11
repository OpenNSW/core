// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package user

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

// fakeStore is an in-memory store. Each err field, when set, is what its method returns.
type fakeStore struct {
	records  map[string]*Record
	byIDP    map[string]string
	inserted []*Record

	// raceIDP, when set, makes InsertIfAbsent add nothing and report a user with this ID as
	// created by another caller first.
	raceIDP string

	getErr, lookupErr, insertErr, updateErr, pingErr error
}

func newFakeStore() *fakeStore {
	return &fakeStore{records: map[string]*Record{}, byIDP: map[string]string{}}
}

func (f *fakeStore) Get(_ context.Context, id string) (*Record, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	r, ok := f.records[id]
	if !ok {
		return nil, ErrUserNotFound
	}
	return r, nil
}

func (f *fakeStore) FindIDByIDPUserID(_ context.Context, idpUserID string) (string, bool, error) {
	if f.lookupErr != nil {
		return "", false, f.lookupErr
	}
	id, ok := f.byIDP[idpUserID]
	return id, ok, nil
}

func (f *fakeStore) InsertIfAbsent(_ context.Context, record *Record) (bool, error) {
	if f.insertErr != nil {
		return false, f.insertErr
	}
	if f.raceIDP != "" {
		f.byIDP[record.IDPUserID] = f.raceIDP
		return false, nil
	}
	if _, ok := f.byIDP[record.IDPUserID]; ok {
		return false, nil
	}
	f.inserted = append(f.inserted, record)
	f.records[record.ID] = record
	f.byIDP[record.IDPUserID] = record.ID
	return true, nil
}

func (f *fakeStore) UpdateData(_ context.Context, id string, data []byte) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	r, ok := f.records[id]
	if !ok {
		return ErrUserNotFound
	}
	r.Data = data
	return nil
}

func (f *fakeStore) Ping(context.Context) error { return f.pingErr }

var errStore = errors.New("store failed")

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
	svc := newService(nil)
	ctx := context.Background()
	if _, err := svc.GetUser(ctx, ""); !errors.Is(err, ErrInvalidUserID) {
		t.Errorf("GetUser: expected ErrInvalidUserID, got %v", err)
	}
	if _, err := svc.GetOrCreateUser(ctx, "", "e", "p", "ou", "h"); !errors.Is(err, ErrInvalidUserID) {
		t.Errorf("GetOrCreateUser: expected ErrInvalidUserID, got %v", err)
	}
	if err := svc.UpdateUserData(ctx, "", []byte(`{}`)); !errors.Is(err, ErrInvalidUserID) {
		t.Errorf("UpdateUserData: expected ErrInvalidUserID, got %v", err)
	}
}

func TestService_GetUser(t *testing.T) {
	st := newFakeStore()
	st.records["u-1"] = &Record{ID: "u-1", Email: "a@example.com"}
	svc := newService(st)

	got, err := svc.GetUser(context.Background(), "u-1")
	if err != nil || got.Email != "a@example.com" {
		t.Fatalf("expected u-1, got %+v, %v", got, err)
	}
	if _, err := svc.GetUser(context.Background(), "missing"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("expected ErrUserNotFound, got %v", err)
	}
	st.getErr = errStore
	if _, err := svc.GetUser(context.Background(), "u-1"); !errors.Is(err, errStore) {
		t.Errorf("expected the store's error, got %v", err)
	}
}

func TestService_GetOrCreateUser_CreatesWithUUIDAndEmptyData(t *testing.T) {
	st := newFakeStore()
	svc := newService(st)

	id, err := svc.GetOrCreateUser(context.Background(), "idp-1", "a@example.com", "+15550100", "OU-1", "ou-1")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if _, err := uuid.Parse(id); err != nil {
		t.Errorf("expected a UUID, got %q", id)
	}
	if len(st.inserted) != 1 {
		t.Fatalf("expected one insert, got %d", len(st.inserted))
	}
	want := Record{ID: id, IDPUserID: "idp-1", Email: "a@example.com", PhoneNumber: "+15550100", OUID: "OU-1", OUHandle: "ou-1"}
	got := *st.inserted[0]
	if string(got.Data) != `{}` {
		t.Errorf("expected data {}, got %s", got.Data)
	}
	got.Data = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("inserted %+v, want %+v", got, want)
	}
}

func TestService_GetOrCreateUser_ReturnsExistingWithoutInsert(t *testing.T) {
	st := newFakeStore()
	st.byIDP["idp-1"] = "u-1"
	svc := newService(st)

	id, err := svc.GetOrCreateUser(context.Background(), "idp-1", "a@example.com", "", "OU-1", "ou-1")
	if err != nil || id != "u-1" {
		t.Fatalf("expected u-1, got %q, %v", id, err)
	}
	if len(st.inserted) != 0 {
		t.Errorf("expected no insert, got %d", len(st.inserted))
	}
}

func TestService_GetOrCreateUser_ReturnsTheIDAnotherCallerCreated(t *testing.T) {
	st := newFakeStore()
	st.raceIDP = "u-other"
	svc := newService(st)

	id, err := svc.GetOrCreateUser(context.Background(), "idp-1", "a@example.com", "", "OU-1", "ou-1")
	if err != nil || id != "u-other" {
		t.Fatalf("expected u-other, got %q, %v", id, err)
	}
}

func TestService_GetOrCreateUser_Errors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fakeStore)
	}{
		{name: "lookup fails", setup: func(f *fakeStore) { f.lookupErr = errStore }},
		{name: "insert fails", setup: func(f *fakeStore) { f.insertErr = errStore }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeStore()
			tt.setup(st)
			id, err := newService(st).GetOrCreateUser(context.Background(), "idp-1", "a@example.com", "", "OU-1", "ou-1")
			if !errors.Is(err, errStore) || id != "" {
				t.Fatalf("expected the store's error and no ID, got %q, %v", id, err)
			}
		})
	}
}

// skipStore adds nothing on insert and never finds the user: a row that blocked the insert
// and was gone before the second lookup.
type skipStore struct{ fakeStore }

func (s *skipStore) InsertIfAbsent(context.Context, *Record) (bool, error) { return false, nil }

// secondLookupFails adds nothing on insert, and fails the lookup after it.
type secondLookupFails struct {
	skipStore
	lookups int
}

func (s *secondLookupFails) FindIDByIDPUserID(context.Context, string) (string, bool, error) {
	s.lookups++
	if s.lookups > 1 {
		return "", false, errStore
	}
	return "", false, nil
}

func TestService_GetOrCreateUser_InsertSkippedAndLookupFails(t *testing.T) {
	st := &secondLookupFails{skipStore: skipStore{fakeStore: *newFakeStore()}}
	id, err := newService(st).GetOrCreateUser(context.Background(), "idp-1", "a@example.com", "", "OU-1", "ou-1")
	if !errors.Is(err, errStore) || id != "" || st.lookups != 2 {
		t.Fatalf("expected the second lookup's error and no ID, got %q, %v after %d lookups", id, err, st.lookups)
	}
}

func TestService_GetOrCreateUser_InsertSkippedAndUserGone(t *testing.T) {
	st := &skipStore{fakeStore: *newFakeStore()}
	id, err := newService(st).GetOrCreateUser(context.Background(), "idp-1", "a@example.com", "", "OU-1", "ou-1")
	if err == nil || id != "" || !strings.Contains(err.Error(), "insert skipped") {
		t.Fatalf("expected an insert-skipped error and no ID, got %q, %v", id, err)
	}
}

func TestService_UpdateUserData(t *testing.T) {
	st := newFakeStore()
	st.records["u-1"] = &Record{ID: "u-1", Data: []byte(`{}`)}
	svc := newService(st)

	if err := svc.UpdateUserData(context.Background(), "u-1", []byte(`{"k":"v"}`)); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if string(st.records["u-1"].Data) != `{"k":"v"}` {
		t.Errorf("expected data to be replaced, got %s", st.records["u-1"].Data)
	}
	if err := svc.UpdateUserData(context.Background(), "missing", []byte(`{}`)); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("expected ErrUserNotFound, got %v", err)
	}
	st.updateErr = errStore
	if err := svc.UpdateUserData(context.Background(), "u-1", []byte(`{}`)); !errors.Is(err, errStore) {
		t.Errorf("expected the store's error, got %v", err)
	}
}

func TestService_Health(t *testing.T) {
	st := newFakeStore()
	svc := newService(st)
	if err := svc.Health(context.Background()); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	st.pingErr = errStore
	if err := svc.Health(context.Background()); !errors.Is(err, errStore) {
		t.Errorf("expected the store's error, got %v", err)
	}
}
