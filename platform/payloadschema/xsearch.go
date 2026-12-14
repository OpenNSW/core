// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package payloadschema

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/message"
)

// SearchQuery asks a search service whether it offers Value to a field with
// the x-search Params given, on a task of manifest version ManifestVersion.
type SearchQuery struct {
	ManifestVersion int
	Params          map[string]any
	Value           string
}

// SearchValidator is a search service as the check sees it: the host
// implements one for each service its forms' x-search names, over that
// service's own lookup.
type SearchValidator interface {
	// Offers reports whether the service offers the value q asks about. An
	// error means it couldn't tell.
	Offers(ctx context.Context, q SearchQuery) (bool, error)
}

// SearchValidators holds the SearchValidator of each search service, by the
// name x-search.service gives it.
type SearchValidators map[string]SearchValidator

// searchCheck checks the search fields of one submission, keeping the first
// lookup that failed.
type searchCheck struct {
	ctx             context.Context
	manifestVersion int
	validators      SearchValidators
	err             error
}

// vocabulary returns the x-search keyword: on a field of type "string", or of
// type "object" holding the value in its "value" member, it names the search
// service whose values the field takes.
func (c *searchCheck) vocabulary() *jsonschema.Vocabulary {
	return &jsonschema.Vocabulary{
		URL: "https://github.com/OpenNSW/ui-packages#x-search",
		Compile: func(_ *jsonschema.CompilerContext, obj map[string]any) (jsonschema.SchemaExt, error) {
			opts, _ := obj["x-search"].(map[string]any)
			service, _ := opts["service"].(string)
			if service == "" || (obj["type"] != "string" && obj["type"] != "object") {
				return nil, nil
			}
			validator := c.validators[service]
			if validator == nil {
				return nil, fmt.Errorf("x-search service %q has no validator", service)
			}
			params, _ := opts["params"].(map[string]any)
			return &xSearch{check: c, service: service, validator: validator, params: params}, nil
		},
	}
}

// xSearch is the x-search keyword of one field.
type xSearch struct {
	check     *searchCheck
	service   string
	validator SearchValidator
	params    map[string]any
}

func (x *xSearch) Validate(ctx *jsonschema.ValidatorContext, v any) {
	switch v := v.(type) {
	case string:
		if !x.offered(v) {
			ctx.AddError(&xSearchKind{service: x.service})
		}
	case map[string]any:
		if value, ok := v["value"].(string); !ok || !x.offered(value) {
			ctx.AddErr(&jsonschema.ValidationError{
				InstanceLocation: append(slices.Clone(ctx.ValueLocation()), "value"),
				ErrorKind:        &xSearchKind{service: x.service},
			})
		}
	}
}

// offered reports whether the service offers value. A failed lookup passes
// here, and is kept for Execute to report.
func (x *xSearch) offered(value string) bool {
	ok, err := x.validator.Offers(x.check.ctx, SearchQuery{ManifestVersion: x.check.manifestVersion, Params: x.params, Value: value})
	if err != nil {
		if x.check.err == nil {
			x.check.err = fmt.Errorf("x-search service %q: %w", x.service, err)
		}
		return true
	}
	return ok
}

// xSearchKind is a value its field's search service doesn't offer.
type xSearchKind struct {
	service string
}

func (k *xSearchKind) KeywordPath() []string { return []string{"x-search"} }

func (k *xSearchKind) LocalizedString(*message.Printer) string {
	return "not a value the " + strconv.Quote(k.service) + " search service offers"
}
