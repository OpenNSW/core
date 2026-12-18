// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestValidNewID(t *testing.T) {
	for _, id := range []string{"acme", "acme-pvt-ltd", "co-1", "123"} {
		if !validNewID(id) {
			t.Errorf("expected %q to be a valid new ID", id)
		}
	}
	for _, id := range []string{"", "Acme", "acme_ltd", "acme ltd", "acme/ltd", "-acme", "acme-", "acme--ltd", "ácme"} {
		if validNewID(id) {
			t.Errorf("expected %q to be refused", id)
		}
	}
}

func TestCheckText(t *testing.T) {
	if err := checkText("name", strings.Repeat("é", 5), 5); err != nil {
		t.Errorf("expected 5 characters to fit 5, counting characters not bytes, got %v", err)
	}
	for name, value := range map[string]string{
		"too long":     strings.Repeat("a", 6),
		"NUL":          "ac\x00me",
		"invalid UTF8": "ac\xffme",
	} {
		if err := checkText("name", value, 5); !errors.Is(err, ErrInvalidCompanyData) || !strings.Contains(err.Error(), "name") {
			t.Errorf("%s: expected ErrInvalidCompanyData naming the field, got %v", name, err)
		}
	}
}

func TestCheckData(t *testing.T) {
	for _, data := range []string{`{}`, `{"k":"v","n":[1,{"x":null}]}`, `{"k":"\\u0000"}`} {
		if err := checkData([]byte(data)); err != nil {
			t.Errorf("expected %s to be accepted, got %v", data, err)
		}
	}
	for _, data := range []string{`[]`, `null`, `"x"`, `{`, `{"k":"a\u0000"}`, `{"a\u0000":1}`, `{"k":[{"x":"\u0000"}]}`} {
		if err := checkData([]byte(data)); !errors.Is(err, ErrInvalidCompanyData) {
			t.Errorf("expected %s to be refused, got %v", data, err)
		}
	}
}

func TestService_WritesRefuseWhatTheDatabaseCannotStore(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	records := map[string]*Record{
		"long id":        {ID: long(maxIDLength + 1), Name: "ACME"},
		"long name":      {ID: "co-2", Name: long(maxNameLength + 1)},
		"long OU handle": {ID: "co-2", Name: "ACME", OUHandle: long(maxOUHandleLength + 1)},
		"NUL in name":    {ID: "co-2", Name: "AC\x00ME"},
		"NUL in role":    {ID: "co-2", Name: "ACME", Roles: Roles{"role\x00a"}},
		"NUL in data":    {ID: "co-2", Name: "ACME", Data: []byte(`{"k":"\u0000"}`)},
	}
	for name, record := range records {
		for writeName, write := range serviceWrites {
			st := newFakeStore()
			copied := *record
			if err := write(newService(st), &copied); !errors.Is(err, ErrInvalidCompanyData) || st.calls != 0 {
				t.Errorf("%s %s: expected ErrInvalidCompanyData before the store, got %v", writeName, name, err)
			}
		}
	}
	st := newFakeStore()
	if err := newService(st).CreateCompany(context.Background(), &Record{ID: long(maxIDLength), Name: long(maxNameLength)}); err != nil {
		t.Errorf("expected values at the limits to be accepted, got %v", err)
	}
}

func TestService_UpdateCompanyFieldsRefusesWhatTheDatabaseCannotStore(t *testing.T) {
	long := strings.Repeat("a", maxNameLength+1)
	for name, fields := range map[string]CompanyFieldsUpdate{
		"long name":      {Name: &long},
		"long OU handle": {OUHandle: &long},
		"NUL in role":    {Roles: &[]string{"role\x00a"}},
		"NUL in data":    {Data: []byte(`{"k":"\u0000"}`)},
	} {
		st := newFakeStore()
		if err := newService(st).UpdateCompanyFields(context.Background(), "co-1", fields); !errors.Is(err, ErrInvalidCompanyData) || st.calls != 0 {
			t.Errorf("%s: expected ErrInvalidCompanyData before the store, got %v", name, err)
		}
	}
}

func TestHandler_HandleCreateCompany_IDForm(t *testing.T) {
	for _, id := range []string{"Acme", "acme ltd", "acme/ltd", "acme_ltd"} {
		stub := &stubService{}
		w := doCreateCompany(NewHandler(stub), `{"id":"`+id+`","name":"ACME","ouHandle":"acme"}`)
		if w.Code != http.StatusBadRequest || stub.written != nil {
			t.Errorf("id %q: expected 400 before the service, got %d", id, w.Code)
		}
	}
	stub := &stubService{}
	if w := doCreateCompany(NewHandler(stub), `{"id":" acme-pvt-ltd ","name":"ACME","ouHandle":"acme"}`); w.Code != http.StatusCreated || stub.written.ID != "acme-pvt-ltd" {
		t.Errorf("expected a trimmed slug ID to be accepted, got %d", w.Code)
	}
}
