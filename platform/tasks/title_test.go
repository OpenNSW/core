// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/OpenNSW/core/taskflow/store"
	"github.com/stretchr/testify/assert"
)

func TestTitle(t *testing.T) {
	record := store.TaskRecord{TaskID: "t-1", TaskTemplateID: "example-task"}
	renders := func(rc string, err error) RenderConfigOf {
		return func(context.Context, store.TaskRecord) (json.RawMessage, error) { return json.RawMessage(rc), err }
	}
	for name, tc := range map[string]struct {
		renderConfigOf RenderConfigOf
		want           string
	}{
		"root title":                    {renders(`{"title":"My Root Title"}`, nil), "My Root Title"},
		"empty title":                   {renders(`{"title":""}`, nil), "example-task"},
		"no title":                      {renders(`{}`, nil), "example-task"},
		"null render config":            {renders(`null`, nil), "example-task"},
		"no render config":              {renders(``, nil), "example-task"},
		"not JSON":                      {renders(`invalid`, nil), "example-task"},
		"render config doesn't load":    {renders(``, errors.New("not in the manifest")), "example-task"},
		"no way to load render configs": {nil, "example-task"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, Title(context.Background(), tc.renderConfigOf, record))
		})
	}
}
