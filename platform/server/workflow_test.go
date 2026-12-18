// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/artifact/testutil"
	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/remote"
	sharedaudit "github.com/OpenNSW/core/shared/audit"
	"github.com/OpenNSW/core/storage"
	"github.com/OpenNSW/core/taskflow/extensions"
	"github.com/OpenNSW/core/taskflow/orchestrator"
	"github.com/OpenNSW/core/taskflow/plugins"
	"github.com/OpenNSW/core/taskflow/store"
	temporalsdk "go.temporal.io/sdk/temporal"

	nswauthn "github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/catalog"
	"github.com/OpenNSW/core/platform/payloadschema"
	"github.com/OpenNSW/core/platform/profile/user"
	nswstorage "github.com/OpenNSW/core/platform/storage"
	"github.com/OpenNSW/core/platform/taskauthz"
	"github.com/OpenNSW/core/platform/tasktypes"
)

type stubPaymentService struct{ payment.Service }
type stubCaseAttributes struct{}

func (stubCaseAttributes) CaseAttributes(context.Context, string) (map[string]any, error) {
	return nil, nil
}

type stubDocSaver struct{}

func (stubDocSaver) Save(context.Context, string, string, io.Reader, int64) (*storage.FileMetadata, error) {
	return &storage.FileMetadata{}, nil
}

type stubHTMLSource struct{}

func (stubHTMLSource) HTMLTemplate(context.Context, string) ([]byte, error) { return nil, nil }

type stubStaticData struct{}

func (stubStaticData) Title(context.Context, int, string, string) (string, bool, error) {
	return "", false, nil
}

func TestRegisterGenericTaskTypes(t *testing.T) {
	t.Run("without payment skips PAYMENT plugin", func(t *testing.T) {
		reg := plugins.NewRegistry()
		err := registerGenericTaskTypes(reg, remote.NewManager(), nil, disabledRefIDs{}, stubHTMLSource{}, stubDocSaver{}, stubStaticData{}, tasktypes.FileTokens{}, stubCaseAttributes{})
		if err != nil {
			t.Fatalf("registerGenericTaskTypes: %v", err)
		}
		for _, tt := range []string{
			tasktypes.TaskTypeUserInput,
			tasktypes.TaskTypeValueWriter,
			tasktypes.TaskTypeExternalReview,
			tasktypes.TaskTypeAuthAPICall,
			tasktypes.TaskTypeRefIDGenerator,
			tasktypes.TaskTypeHTMLDocumentGenerator,
			tasktypes.TaskTypeRemoteFileArchiver,
		} {
			if _, ok := reg.Get(tt); !ok {
				t.Errorf("%s was not registered", tt)
			}
		}
		if _, ok := reg.Get(tasktypes.TaskTypePayment); ok {
			t.Errorf("PAYMENT should not be registered when paymentService is nil")
		}
	})

	t.Run("with payment registers PAYMENT plugin", func(t *testing.T) {
		reg := plugins.NewRegistry()
		err := registerGenericTaskTypes(reg, remote.NewManager(), stubPaymentService{}, disabledRefIDs{}, stubHTMLSource{}, stubDocSaver{}, stubStaticData{}, tasktypes.FileTokens{}, stubCaseAttributes{})
		if err != nil {
			t.Fatalf("registerGenericTaskTypes: %v", err)
		}
		if _, ok := reg.Get(tasktypes.TaskTypePayment); !ok {
			t.Errorf("PAYMENT was not registered")
		}
	})

	t.Run("duplicate fails cleanly", func(t *testing.T) {
		reg := plugins.NewRegistry()
		_ = reg.Register(tasktypes.TaskTypePayment, tasktypes.NewValueWriterPlugin())
		err := registerGenericTaskTypes(reg, remote.NewManager(), stubPaymentService{}, disabledRefIDs{}, stubHTMLSource{}, stubDocSaver{}, stubStaticData{}, tasktypes.FileTokens{}, stubCaseAttributes{})
		if err == nil {
			t.Fatal("expected duplicate registration error")
		}
	})
}

type draftStore struct {
	store.TaskStore
	record  store.TaskRecord
	drafted bool
}

func (s *draftStore) GetTask(_ context.Context, taskID string) (store.TaskRecord, error) {
	if taskID != s.record.TaskID {
		return store.TaskRecord{}, store.ErrTaskNotFound
	}
	return s.record, nil
}

func (s *draftStore) WriteDraft(context.Context, string, string, int64, map[string]any) (int64, error) {
	s.drafted = true
	return 1, nil
}

type allowAllExt struct{ ran bool }

func (a *allowAllExt) Execute(context.Context, *store.TaskRecord, map[string]any, json.RawMessage) error {
	a.ran = true
	return nil
}

func TestTaskManagerOptions_RequiresAuthzExtension(t *testing.T) {
	set, err := artifact.LoadSet(context.Background(), testutil.MemLoader{
		"manifest_v1.json": []byte(`{"artifacts":[{"id":"no_rule","kind":"subtask_template","path":"no_rule.json"},{"id":"with_rule","kind":"subtask_template","path":"with_rule.json"}]}`),
		"no_rule.json":     []byte(`{"id":"no_rule","task_type":"USER_INPUT","output_namespace":"userform","draft":{"command":"save_as_draft"}}`),
		"with_rule.json":   []byte(`{"id":"with_rule","task_type":"USER_INPUT","output_namespace":"userform","draft":{"command":"save_as_draft"},"extensions":[{"id":"authz","phase":"PRE_RESUME","properties":{"PENDING_USER":{"save_as_draft":["role-a"]}}}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	draft := func(template string, ext extensions.TaskExtension) (bool, error) {
		ds := &draftStore{record: store.TaskRecord{TaskID: "t1", ActiveStepID: "s1", State: "PENDING_USER", ActiveTaskTemplateID: template, ManifestVersion: 1}}
		exts := extensions.NewRegistry()
		if ext != nil {
			_ = exts.Register("authz", ext)
		}
		tm := orchestrator.NewTaskManager(ds, set, plugins.NewRegistry(), exts, nil, nil, nil, taskManagerOptions()...)
		err := tm.SaveDraft(context.Background(), "t1", "s1", map[string]any{"k": "v"})
		return ds.drafted, err
	}

	if drafted, err := draft("no_rule", nil); !errors.Is(err, orchestrator.ErrStepNotGuarded) || drafted {
		t.Fatalf("no_rule: drafted=%v err=%v, want ErrStepNotGuarded", drafted, err)
	}
	allow := &allowAllExt{}
	if drafted, err := draft("with_rule", allow); err != nil || !drafted || !allow.ran {
		t.Fatalf("with_rule: drafted=%v ran=%v err=%v", drafted, allow.ran, err)
	}
}

func TestWorkflowDefinitionLoader_MissingIsNonRetryable(t *testing.T) {
	set, err := artifact.LoadSet(context.Background(), testutil.MemLoader{
		"manifest_v1.json": []byte(`{"artifacts":[]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	load := workflowDefinitionLoader(set)
	_, err = load(1, "missing")
	var appErr *temporalsdk.ApplicationError
	if !errors.As(err, &appErr) || !appErr.NonRetryable() {
		t.Fatalf("err = %v, want non-retryable ApplicationError", err)
	}
}

func TestInternalUploadTypesByClient(t *testing.T) {
	cat := &catalog.Catalog{Clients: map[string]string{"partner": "PARTNER_CLIENT"}}

	got, err := internalUploadTypesByClient(nswstorage.Config{
		Config:                     storage.Config{Type: storage.TypeLocal},
		AllowedInternalUploadTypes: map[string][]string{"partner": {"application/pdf"}},
	}, cat)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(got["PARTNER_CLIENT"]) != 1 || got["PARTNER_CLIENT"][0] != "application/pdf" {
		t.Fatalf("got = %v", got)
	}

	if _, err := internalUploadTypesByClient(nswstorage.Config{
		Config:                     storage.Config{Type: storage.TypeLocal},
		AllowedInternalUploadTypes: map[string][]string{"unknown": {"application/pdf"}},
	}, cat); err == nil {
		t.Fatal("expected unknown client error")
	}

	proxyGot, err := internalUploadTypesByClient(nswstorage.Config{
		Config:                     storage.Config{Type: nswstorage.TypeProxy},
		AllowedInternalUploadTypes: map[string][]string{"unknown": {"application/pdf"}},
	}, cat)
	if err != nil || proxyGot != nil {
		t.Fatalf("proxy mode = (%v, %v), want (nil, nil)", proxyGot, err)
	}
}

type stubUserService struct {
	user.Service
	gotIDP, gotEmail, gotPhone, gotOUID, gotOUHandle string
	rec                                              *user.Record
	err                                              error
}

func (s *stubUserService) GetOrCreateUser(_ context.Context, idpID, email, phone, ouID, ouHandle string) (string, error) {
	s.gotIDP, s.gotEmail, s.gotPhone, s.gotOUID, s.gotOUHandle = idpID, email, phone, ouID, ouHandle
	return "user-123", s.err
}

func (s *stubUserService) GetUser(context.Context, string) (*user.Record, error) {
	return s.rec, s.err
}

func TestAuthUserProfileAdapterAndDisplayNames(t *testing.T) {
	svc := &stubUserService{rec: &user.Record{Email: "a@example.com"}}
	adapter := &authUserProfileAdapter{svc: svc}
	id, err := adapter.GetOrCreateUser(context.Background(), &nswauthn.Principal{
		IDPUserID:   "sub-1",
		Email:       "a@example.com",
		PhoneNumber: "+1",
		OUID:        "ou-1",
		OUHandle:    "acme",
	})
	if err != nil || id != "user-123" || svc.gotOUHandle != "acme" {
		t.Fatalf("GetOrCreateUser = (%q, %v), ouHandle=%q", id, err, svc.gotOUHandle)
	}

	names := userDisplayNames{svc: svc}
	if name, err := names.GetDisplayName(context.Background(), "user-123"); err != nil || name != "a@example.com" {
		t.Fatalf("GetDisplayName = (%q, %v)", name, err)
	}

	svc.err = user.ErrUserNotFound
	if name, err := names.GetDisplayName(context.Background(), "missing"); err != nil || name != "" {
		t.Fatalf("missing user GetDisplayName = (%q, %v), want empty nil", name, err)
	}
}

type auditableStub struct{ attached bool }

func (a *auditableStub) WithAuditor(sharedaudit.Auditor) { a.attached = true }

func TestAttachAuditor(t *testing.T) {
	s := &auditableStub{}
	if !attachAuditor(s, nil) || !s.attached {
		t.Fatal("expected attachAuditor to attach")
	}
	if attachAuditor(struct{}{}, nil) {
		t.Fatal("expected attachAuditor to return false for non-auditable service")
	}
}

func TestWarmArtifacts_StopsCleanly(t *testing.T) {
	set, err := artifact.LoadSet(context.Background(), testutil.MemLoader{
		"manifest_v1.json": []byte(`{"artifacts":[]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := warmArtifacts(context.Background(), set, time.Second)
	stop()
	stop() // idempotent
}

func TestWireParentRunner_NilActivator(t *testing.T) {
	if _, _, err := wireParentRunner(nil, "default", nil, nil, nil); err == nil || !strings.Contains(err.Error(), "parent task activator cannot be nil") {
		t.Fatalf("wireParentRunner(nil) = %v, want nil activator error", err)
	}
}

type stubStorageService struct{ nswstorage.Service }

func TestInitTask_HostPluginHookError(t *testing.T) {
	wantErr := errors.New("boom")
	_, _, err := initTask(taskInitArgs{
		remoteManager:  remote.NewManager(),
		refIDs:         disabledRefIDs{},
		storageService: stubStorageService{},
		caseAttrs:      stubCaseAttributes{},
		opts: buildOptions{
			taskPluginHooks: []func(PluginDeps, *plugins.Registry) error{
				func(PluginDeps, *plugins.Registry) error { return wantErr },
			},
		},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("initTask err = %v, want %v", err, wantErr)
	}
}

func TestRegisterNotify_EmptyProviders(t *testing.T) {
	reg := extensions.NewRegistry()
	if err := registerNotify(reg, NotificationConfig{}, registryTemplateProvider{}); err != nil {
		t.Fatalf("registerNotify(empty) = %v, want nil", err)
	}
}

func TestStepCanAct_EmptyTemplateID(t *testing.T) {
	canAct := stepCanAct(nil, nil)
	ok, err := canAct(context.Background(), store.TaskRecord{}, taskauthz.Input{})
	if err != nil || ok {
		t.Fatalf("stepCanAct(empty template) = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestInitArtifacts_InvalidLoader(t *testing.T) {
	if _, err := initArtifacts(context.Background(), &Config{}); err == nil {
		t.Fatal("initArtifacts(empty) = nil, want error")
	}
}

func TestStorageWiringHelpers(t *testing.T) {
	if _, err := newFileAccess(nswstorage.Config{TokenKeyset: "not-a-keyset"}); err == nil {
		t.Fatal("newFileAccess(bad keyset) = nil, want error")
	}
	keyset := "k1:" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	access, err := newFileAccess(nswstorage.Config{TokenKeyset: keyset})
	if err != nil || access == nil {
		t.Fatalf("newFileAccess(valid) = (%v, %v), want non-nil", access, err)
	}
	if h := newFileHandler(&nswstorage.Stack{}, access, nil); h == nil {
		t.Fatal("newFileHandler returned nil")
	}
	if b := taskFileBinding(nswstorage.Config{Config: storage.Config{Type: nswstorage.TypeProxy}}, access, nil); b == nil {
		t.Fatal("taskFileBinding(proxy) returned nil")
	}
}

func TestBuildSearchValidators_StaticDataAndHostHooks(t *testing.T) {
	set, err := artifact.LoadSet(context.Background(), testutil.MemLoader{
		"ports.json":       []byte(`{"data":[{"const":"LKCMB","title":"COLOMBO"}]}`),
		"manifest_v1.json": []byte(`{"artifacts":[{"id":"ports","kind":"static_data","path":"ports.json"}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	validators := buildSearchValidators(PluginDeps{Artifacts: set}, []func(PluginDeps) payloadschema.SearchValidators{
		func(deps PluginDeps) payloadschema.SearchValidators {
			if deps.Artifacts != set {
				t.Fatal("hook did not receive PluginDeps.Artifacts")
			}
			return payloadschema.SearchValidators{"custom": stubSearchValidator{}}
		},
	})

	staticValidator := validators["static-data"]
	if staticValidator == nil {
		t.Fatal("expected built-in static-data search validator")
	}
	if ok, err := staticValidator.Offers(context.Background(), payloadschema.SearchQuery{
		ManifestVersion: 1,
		Params:          map[string]any{"id": "ports"},
		Value:           "LKCMB",
	}); err != nil || !ok {
		t.Fatalf("static-data Offers(LKCMB) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := staticValidator.Offers(context.Background(), payloadschema.SearchQuery{
		ManifestVersion: 1,
		Params:          map[string]any{"id": "ports"},
		Value:           "XXABC",
	}); err != nil || ok {
		t.Fatalf("static-data Offers(XXABC) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := staticValidator.Offers(context.Background(), payloadschema.SearchQuery{
		ManifestVersion: 1,
		Value:           "LKCMB",
	}); err == nil {
		t.Fatal("expected error when x-search params omit id")
	}
	if validators["custom"] == nil {
		t.Fatal("expected host search validator to be merged")
	}
}
