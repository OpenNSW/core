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
	// identityUpdates holds each UpdateIdentity call's ID and values, failed calls included.
	identityUpdates []Record

	// raceRecord, when set, makes InsertIfAbsent add nothing and store raceRecord instead, as
	// another caller would have first.
	raceRecord *Record

	getErr, lookupErr, insertErr, identityErr, updateErr, pingErr error
}

func newFakeStore() *fakeStore {
	return &fakeStore{records: map[string]*Record{}, byIDP: map[string]string{}}
}

// add stores record as an existing user's.
func (f *fakeStore) add(record *Record) {
	f.records[record.ID] = record
	f.byIDP[record.IDPUserID] = record.ID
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

// FindByIDPUserID returns a copy of the user's record, as a database read would.
func (f *fakeStore) FindByIDPUserID(_ context.Context, idpUserID string) (*Record, bool, error) {
	if f.lookupErr != nil {
		return nil, false, f.lookupErr
	}
	r, ok := f.records[f.byIDP[idpUserID]]
	if !ok {
		return nil, false, nil
	}
	found := *r
	return &found, true, nil
}

func (f *fakeStore) InsertIfAbsent(_ context.Context, record *Record) (bool, error) {
	if f.insertErr != nil {
		return false, f.insertErr
	}
	if f.raceRecord != nil {
		f.add(f.raceRecord)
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

func (f *fakeStore) UpdateIdentity(_ context.Context, id, email, phone, ouID, ouHandle string) error {
	f.identityUpdates = append(f.identityUpdates, Record{ID: id, Email: email, PhoneNumber: phone, OUID: ouID, OUHandle: ouHandle})
	if f.identityErr != nil {
		return f.identityErr
	}
	r, ok := f.records[id]
	if !ok {
		return ErrUserNotFound
	}
	r.Email, r.PhoneNumber, r.OUID, r.OUHandle = email, phone, ouID, ouHandle
	return nil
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

// existingUser is the record of a user who has signed in before.
func existingUser() *Record {
	return &Record{ID: "u-1", IDPUserID: "idp-1", Email: "a@example.com", PhoneNumber: "+15550100",
		OUID: "OU-1", OUHandle: "ou-1", Data: []byte(`{}`)}
}

func TestService_GetOrCreateUser_ReturnsExistingWithoutWrites(t *testing.T) {
	tests := []struct {
		name  string
		phone string
	}{
		{name: "with a phone number", phone: "+15550100"},
		// The store reads a NULL phone_number as "".
		{name: "without a phone number", phone: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeStore()
			stored := existingUser()
			stored.PhoneNumber = tt.phone
			st.add(stored)

			id, err := newService(st).GetOrCreateUser(context.Background(), "idp-1", "a@example.com", tt.phone, "OU-1", "ou-1")
			if err != nil || id != "u-1" {
				t.Fatalf("expected u-1, got %q, %v", id, err)
			}
			if len(st.inserted) != 0 || len(st.identityUpdates) != 0 {
				t.Errorf("expected no writes, got %d inserts and %d identity updates", len(st.inserted), len(st.identityUpdates))
			}
		})
	}
}

func TestService_GetOrCreateUser_UpdatesAChangedIdentity(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Record)
	}{
		{name: "email", change: func(r *Record) { r.Email = "b@example.com" }},
		{name: "phone number", change: func(r *Record) { r.PhoneNumber = "+15550199" }},
		{name: "phone number removed", change: func(r *Record) { r.PhoneNumber = "" }},
		{name: "OU ID", change: func(r *Record) { r.OUID = "OU-2" }},
		{name: "OU handle", change: func(r *Record) { r.OUHandle = "ou-2" }},
		{name: "OU ID and handle", change: func(r *Record) { r.OUID, r.OUHandle = "OU-2", "ou-2" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeStore()
			st.add(existingUser())
			token := existingUser()
			tt.change(token)

			id, err := newService(st).GetOrCreateUser(context.Background(), "idp-1",
				token.Email, token.PhoneNumber, token.OUID, token.OUHandle)
			if err != nil || id != "u-1" {
				t.Fatalf("expected u-1, got %q, %v", id, err)
			}
			want := []Record{{ID: "u-1", Email: token.Email, PhoneNumber: token.PhoneNumber, OUID: token.OUID, OUHandle: token.OUHandle}}
			if !reflect.DeepEqual(st.identityUpdates, want) {
				t.Errorf("identity updates %+v, want %+v", st.identityUpdates, want)
			}
			if len(st.inserted) != 0 {
				t.Errorf("expected no insert, got %d", len(st.inserted))
			}
		})
	}
}

func TestService_GetOrCreateUser_ReturnsTheIDWhenTheIdentityUpdateFails(t *testing.T) {
	st := newFakeStore()
	st.add(existingUser())
	st.identityErr = errStore

	id, err := newService(st).GetOrCreateUser(context.Background(), "idp-1", "a@example.com", "+15550100", "OU-2", "ou-2")
	if err != nil || id != "u-1" {
		t.Fatalf("expected u-1 and no error, got %q, %v", id, err)
	}
	if len(st.identityUpdates) != 1 {
		t.Errorf("expected one identity update, got %d", len(st.identityUpdates))
	}
}

func TestService_GetOrCreateUser_ReturnsTheIDAnotherCallerCreated(t *testing.T) {
	tests := []struct {
		name        string
		ouHandle    string
		wantUpdates []Record
	}{
		{name: "same identity", ouHandle: "ou-1"},
		{name: "different identity", ouHandle: "ou-2",
			wantUpdates: []Record{{ID: "u-other", Email: "a@example.com", PhoneNumber: "+15550100", OUID: "OU-1", OUHandle: "ou-2"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeStore()
			other := existingUser()
			other.ID = "u-other"
			st.raceRecord = other

			id, err := newService(st).GetOrCreateUser(context.Background(), "idp-1", "a@example.com", "+15550100", "OU-1", tt.ouHandle)
			if err != nil || id != "u-other" {
				t.Fatalf("expected u-other, got %q, %v", id, err)
			}
			if !reflect.DeepEqual(st.identityUpdates, tt.wantUpdates) {
				t.Errorf("identity updates %+v, want %+v", st.identityUpdates, tt.wantUpdates)
			}
		})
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

func (s *secondLookupFails) FindByIDPUserID(context.Context, string) (*Record, bool, error) {
	s.lookups++
	if s.lookups > 1 {
		return nil, false, errStore
	}
	return nil, false, nil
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
