// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package payloadschema

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/OpenNSW/core/taskflow/store"
)

// lists offers the values of the list its params' "id" names, or fails with
// err. asked counts the values it was asked about.
type lists struct {
	byID  map[string][]string
	err   error
	asked int
}

func (l *lists) Offers(_ context.Context, q SearchQuery) (bool, error) {
	l.asked++
	if l.err != nil {
		return false, l.err
	}
	id, _ := q.Params["id"].(string)
	return slices.Contains(l.byID[id], q.Value), nil
}

func colourLists() *lists {
	return &lists{byID: map[string][]string{"colours": {"red", "blue"}, "sizes": {"small", "large"}}}
}

// offersFunc is a SearchValidator that answers with the function.
type offersFunc func(ctx context.Context, q SearchQuery) (bool, error)

func (f offersFunc) Offers(ctx context.Context, q SearchQuery) (bool, error) { return f(ctx, q) }

// searchForm has a search field for each type the search control stores a
// value as, and schemas it doesn't render as one.
const searchForm = `{"schema": {
	"type": "object",
	"properties": {
		"colour": {"type": "string", "x-search": {"service": "lists", "params": {"id": "colours"}}},
		"colours": {"type": "array", "items": {"type": "string", "x-search": {"service": "lists", "params": {"id": "colours"}}}},
		"size": {"type": "object", "properties": {"value": {"type": "string"}, "label": {"type": "string"}},
			"x-search": {"service": "lists", "params": {"id": "sizes"}}},
		"tags": {"type": "array", "x-search": {"service": "lists", "params": {"id": "colours"}}},
		"note": {"type": "string", "x-search": {"mode": "small-list"}},
		"free": {"x-search": {"service": "lists", "params": {"id": "colours"}}}
	}
}}`

func TestExtension_Execute_XSearch(t *testing.T) {
	notOffered := `not a value the "lists" search service offers`
	tests := []struct {
		name    string
		draft   bool
		payload string
		want    []Violation
	}{
		{name: "values the service offers", payload: `{"colour": "red", "colours": ["red", "blue"], "size": {"value": "small", "label": "Small"}}`},
		{name: "a value it doesn't offer", payload: `{"colour": "pink"}`,
			want: []Violation{{"/colour", notOffered}}},
		{name: "a list's value", payload: `{"colours": ["red", "pink"]}`,
			want: []Violation{{"/colours/1", notOffered}}},
		{name: "an object's value", payload: `{"size": {"value": "huge", "label": "Small"}}`,
			want: []Violation{{"/size/value", notOffered}}},
		{name: "an object without a value", payload: `{"size": {"label": "Small"}}`,
			want: []Violation{{"/size/value", notOffered}}},
		{name: "a value of another type", payload: `{"colour": 5}`,
			want: []Violation{{"/colour", "got number, want string"}}},
		{name: "schemas the search control doesn't render", payload: `{"tags": ["pink"], "note": "pink", "free": "pink"}`},
		{name: "a draft", draft: true, payload: `{"colour": "pink", "size": {"label": "Small"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.draft {
				ctx = WithDraft(ctx)
			}
			colours := colourLists()
			ext := NewExtension(fakeForms{"form": searchForm}.form, namespace("form"), SearchValidators{"lists": colours})
			err := ext.Execute(ctx, &store.TaskRecord{}, decode(t, tt.payload), naming("form"))

			if tt.draft && colours.asked > 0 {
				t.Errorf("a draft asked the search service about %d values; want none", colours.asked)
			}
			if tt.want == nil {
				if err != nil {
					t.Fatalf("Execute() = %v; want nil", err)
				}
				return
			}
			var invalid *InvalidPayloadError
			if !errors.As(err, &invalid) {
				t.Fatalf("Execute() = %v; want an *InvalidPayloadError", err)
			}
			if !sameViolations(invalid.Violations, tt.want) {
				t.Errorf("violations = %v, want %v", invalid.Violations, tt.want)
			}
		})
	}
}

// A validator is asked with the request's context, the task's manifest
// version and the field's params.
func TestExtension_Execute_XSearchQuery(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "request")
	var asked []any
	validators := SearchValidators{"lists": offersFunc(func(ctx context.Context, q SearchQuery) (bool, error) {
		asked = append(asked, ctx.Value(key{}), q.ManifestVersion, q.Params["id"], q.Value)
		return true, nil
	})}
	ext := NewExtension(fakeForms{"form": searchForm}.form, namespace("form"), validators)

	if err := ext.Execute(ctx, &store.TaskRecord{ManifestVersion: 3}, decode(t, `{"size": {"value": "small"}}`), naming("form")); err != nil {
		t.Fatalf("Execute() = %v; want nil", err)
	}
	if want := []any{"request", 3, "sizes", "small"}; !slices.Equal(asked, want) {
		t.Errorf("asked with %v; want %v", asked, want)
	}
}

// Values the read-only check holds aren't judged by x-search, which still
// applies to the values the user sets.
func TestExtension_Execute_XSearchSkipsReadOnly(t *testing.T) {
	const form = `{"schema": {
		"type": "object",
		"properties": {
			"colour": {"type": "string", "readOnly": true, "x-search": {"service": "lists", "params": {"id": "colours"}}},
			"size": {"type": "object", "properties": {"value": {"type": "string", "readOnly": true}},
				"x-search": {"service": "lists", "params": {"id": "sizes"}}},
			"other": {"type": "string", "x-search": {"service": "lists", "params": {"id": "colours"}}}
		}
	}}`
	const stored = `{"colour": "pink", "size": {"value": "huge"}}`
	record := &store.TaskRecord{Data: map[string]any{"form": decode(t, stored)}}
	ext := NewExtension(fakeForms{"form": form}.form, namespace("form"), SearchValidators{"lists": colourLists()})

	payload := decode(t, stored)
	if err := ext.Execute(context.Background(), record, payload, naming("form")); err != nil {
		t.Fatalf("Execute() = %v; want nil", err)
	}
	payload["other"] = "pink"
	err := ext.Execute(context.Background(), record, payload, naming("form"))
	var invalid *InvalidPayloadError
	if !errors.As(err, &invalid) {
		t.Fatalf("Execute() = %v; want an *InvalidPayloadError", err)
	}
	if want := []Violation{{"/other", `not a value the "lists" search service offers`}}; !sameViolations(invalid.Violations, want) {
		t.Errorf("violations = %v, want %v", invalid.Violations, want)
	}
}

// A submission whose search fields can't be checked fails as the server's
// error, not an invalid payload. A draft looks nothing up, so a failed lookup
// can't fail it, but a form naming a service with no validator doesn't
// compile, so its drafts fail too.
func TestExtension_Execute_XSearchCantCheck(t *testing.T) {
	unavailable := errors.New("lists unavailable")
	tests := []struct {
		name       string
		validators SearchValidators
		payload    string
		want       error
		draftFails bool
	}{
		{name: "a failed lookup", validators: SearchValidators{"lists": &lists{err: unavailable}},
			payload: `{"colour": "red"}`, want: unavailable},
		{name: "failed lookups beside a violation", validators: SearchValidators{"lists": &lists{err: unavailable}},
			payload: `{"colour": "red", "colours": ["blue"], "size": 5}`, want: unavailable},
		{name: "a service with no validator", payload: `{"colour": "red"}`, draftFails: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext := NewExtension(fakeForms{"form": searchForm}.form, namespace("form"), tt.validators)

			err := ext.Execute(context.Background(), &store.TaskRecord{}, decode(t, tt.payload), naming("form"))
			if err == nil || errors.Is(err, ErrInvalidPayload) || (tt.want != nil && !errors.Is(err, tt.want)) {
				t.Fatalf("Execute() = %v; want an error matching %v, not ErrInvalidPayload", err, tt.want)
			}
			err = ext.Execute(WithDraft(context.Background()), &store.TaskRecord{}, decode(t, tt.payload), naming("form"))
			switch {
			case tt.draftFails && (err == nil || errors.Is(err, ErrInvalidPayload)):
				t.Errorf("draft Execute() = %v; want an error, not ErrInvalidPayload", err)
			case !tt.draftFails && err != nil:
				t.Errorf("draft Execute() = %v; want nil", err)
			}
		})
	}
}
