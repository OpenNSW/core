// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package steptemplate_test

import (
	"context"
	"errors"
	"testing"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/artifact/adapter/steptemplate"
	"github.com/OpenNSW/core/artifact/adapter/types"
	"github.com/OpenNSW/core/artifact/testutil"
)

func TestStepTemplateAdapter(t *testing.T) {
	t.Run("Load returns unwrapped step template", func(t *testing.T) {
		m := testutil.MemLoader{
			"subtask_v1.json": []byte(`{"id": "test_step", "task_type": "USER_INPUT", "plugin_properties": {"form_id": "form_1"}, "output_namespace": "out"}`),
		}
		reg := artifact.NewRegistry(m)
		reg.RegisterArtifact("test_step", "subtask_template", "", "subtask_v1.json")

		template, err := steptemplate.Load(context.Background(), reg, "test_step")
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if template.ID != "test_step" {
			t.Errorf("expected ID 'test_step', got %q", template.ID)
		}
		if template.PluginType != "USER_INPUT" {
			t.Errorf("expected PluginType 'USER_INPUT', got %q", template.PluginType)
		}
		if template.OutputNamespace != "out" {
			t.Errorf("expected OutputNamespace 'out', got %q", template.OutputNamespace)
		}
	})

	t.Run("Load returns the draft config", func(t *testing.T) {
		m := testutil.MemLoader{
			"subtask_v1.json": []byte(`{"id": "test_step", "task_type": "USER_INPUT", "output_namespace": "out", "draft": {"command": "save_as_draft"}}`),
		}
		reg := artifact.NewRegistry(m)
		reg.RegisterArtifact("test_step", "subtask_template", "", "subtask_v1.json")

		template, err := steptemplate.Load(context.Background(), reg, "test_step")
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if template.Draft == nil || template.Draft.Command != "save_as_draft" {
			t.Errorf("Draft = %+v, want command save_as_draft", template.Draft)
		}
	})

	t.Run("Load returns extension modes, empty when not set", func(t *testing.T) {
		m := testutil.MemLoader{
			"subtask_v1.json": []byte(`{"id": "test_step", "task_type": "USER_INPUT", "extensions": [
				{"id": "authz", "phase": "PRE_RESUME"},
				{"id": "notify", "phase": "PRE_RESUME", "mode": "ASYNC"}
			]}`),
		}
		reg := artifact.NewRegistry(m)
		reg.RegisterArtifact("test_step", "subtask_template", "", "subtask_v1.json")

		template, err := steptemplate.Load(context.Background(), reg, "test_step")
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if got := []types.ExecutionMode{template.Extensions[0].Mode, template.Extensions[1].Mode}; got[0] != "" || got[1] != types.ModeAsync {
			t.Errorf("modes = %q, want [\"\" %q]", got, types.ModeAsync)
		}
	})

	for name, raw := range map[string]string{
		"draft without a command":   `{"id": "test_step", "task_type": "USER_INPUT", "output_namespace": "out", "draft": {}}`,
		"draft without a namespace": `{"id": "test_step", "task_type": "USER_INPUT", "draft": {"command": "save_as_draft"}}`,
		"extension with an unknown mode": `{"id": "test_step", "task_type": "USER_INPUT", "extensions": [
			{"id": "authz", "phase": "PRE_RESUME", "mode": "BACKGROUND"}]}`,
		"extension with a lower-case mode": `{"id": "test_step", "task_type": "USER_INPUT", "extensions": [
			{"id": "authz", "phase": "PRE_RESUME", "mode": "sync"}]}`,
		"extension with a task phase": `{"id": "test_step", "task_type": "USER_INPUT", "extensions": [
			{"id": "audit", "phase": "TASK_STARTED"}]}`,
		"extension with an unknown phase": `{"id": "test_step", "task_type": "USER_INPUT", "extensions": [
			{"id": "authz", "phase": "PRE_RESUM"}]}`,
	} {
		t.Run("Load rejects a "+name, func(t *testing.T) {
			reg := artifact.NewRegistry(testutil.MemLoader{"subtask_v1.json": []byte(raw)})
			reg.RegisterArtifact("test_step", "subtask_template", "", "subtask_v1.json")

			if _, err := steptemplate.Load(context.Background(), reg, "test_step"); err == nil {
				t.Error("expected an error, got nil")
			}
		})
	}

	t.Run("Load missing returns ErrNotFound", func(t *testing.T) {
		reg := artifact.NewRegistry(testutil.MemLoader{})
		_, err := steptemplate.Load(context.Background(), reg, "missing")
		if !errors.Is(err, artifact.ErrNotFound) {
			t.Errorf("expected ErrNotFound, got %v", err)
		}
	})
}
