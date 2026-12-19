// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	sharedaudit "github.com/OpenNSW/core/shared/audit"
)

type captureAuditor struct {
	events []sharedaudit.Event
}

func (c *captureAuditor) Audit(_ context.Context, e sharedaudit.Event) {
	c.events = append(c.events, e)
}

func TestService_SaveDownloadDelete_Audit(t *testing.T) {
	mock := &MockDriver{SavedBody: []byte("body")}
	svc := NewService(mock)
	cap := &captureAuditor{}
	svc.WithAuditor(cap)

	ctx := context.Background()
	meta, err := svc.Save(ctx, "doc.pdf", "application/pdf", bytes.NewReader([]byte("body")), 4)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(cap.events) != 1 {
		t.Fatalf("after Save: %d events, want 1", len(cap.events))
	}
	assertStorageEvent(t, cap.events[0], sharedaudit.ActionCreate, sharedaudit.StatusSuccess, meta.Key)

	body, _, err := svc.Download(ctx, meta.Key)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
	if len(cap.events) != 2 {
		t.Fatalf("after Download: %d events, want 2", len(cap.events))
	}
	assertStorageEvent(t, cap.events[1], sharedaudit.ActionRead, sharedaudit.StatusSuccess, meta.Key)

	if err := svc.Delete(ctx, meta.Key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(cap.events) != 3 {
		t.Fatalf("after Delete: %d events, want 3", len(cap.events))
	}
	assertStorageEvent(t, cap.events[2], sharedaudit.ActionDelete, sharedaudit.StatusSuccess, meta.Key)
}

func TestService_SaveDownloadDelete_AuditFailures(t *testing.T) {
	t.Run("Save", func(t *testing.T) {
		want := errors.New("disk full")
		svc := NewService(&MockDriver{SaveErr: want})
		cap := &captureAuditor{}
		svc.WithAuditor(cap)
		_, err := svc.Save(context.Background(), "doc.pdf", "application/pdf", bytes.NewReader([]byte("x")), 1)
		if !errors.Is(err, want) {
			t.Fatalf("Save err = %v, want wrap of %v", err, want)
		}
		if len(cap.events) != 1 {
			t.Fatalf("events = %d, want 1", len(cap.events))
		}
		e := cap.events[0]
		assertStorageEvent(t, e, sharedaudit.ActionCreate, sharedaudit.StatusFailure, e.TargetID)
		if e.TargetID == "" {
			t.Fatal("failure audit must still name the storage key")
		}
	})

	t.Run("Download invalid key", func(t *testing.T) {
		svc := NewService(&MockDriver{})
		cap := &captureAuditor{}
		svc.WithAuditor(cap)
		_, _, err := svc.Download(context.Background(), "not-a-uuid")
		if !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("err = %v, want ErrInvalidKey", err)
		}
		if len(cap.events) != 1 {
			t.Fatalf("events = %d, want 1", len(cap.events))
		}
		assertStorageEvent(t, cap.events[0], sharedaudit.ActionRead, sharedaudit.StatusFailure, "not-a-uuid")
	})

	t.Run("Delete invalid key", func(t *testing.T) {
		svc := NewService(&MockDriver{})
		cap := &captureAuditor{}
		svc.WithAuditor(cap)
		err := svc.Delete(context.Background(), "not-a-uuid")
		if !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("err = %v, want ErrInvalidKey", err)
		}
		assertStorageEvent(t, cap.events[0], sharedaudit.ActionDelete, sharedaudit.StatusFailure, "not-a-uuid")
	})
}

func TestService_UploadAndDownloadURL_NotAudited(t *testing.T) {
	mock := &MockDriver{SavedBody: []byte("x"), StoredType: "application/pdf"}
	svc := NewService(mock)
	cap := &captureAuditor{}
	svc.WithAuditor(cap)

	meta, err := svc.Upload(context.Background(), "a.pdf", 4, "application/pdf")
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := svc.DownloadURL(context.Background(), meta.Key); err != nil {
		t.Fatalf("DownloadURL: %v", err)
	}
	if len(cap.events) != 0 {
		t.Fatalf("Upload/DownloadURL must not audit on Service; got %+v", cap.events)
	}
}

func TestService_WithAuditor_NilDisables(t *testing.T) {
	svc := NewService(&MockDriver{})
	cap := &captureAuditor{}
	svc.WithAuditor(cap)
	svc.WithAuditor(nil)
	if _, err := svc.Save(context.Background(), "a.pdf", "application/pdf", bytes.NewReader([]byte("x")), 1); err != nil {
		t.Fatal(err)
	}
	if len(cap.events) != 0 {
		t.Fatalf("nil auditor must disable recording; got %d", len(cap.events))
	}
}

func assertStorageEvent(t *testing.T, e sharedaudit.Event, action sharedaudit.Action, status sharedaudit.Status, key string) {
	t.Helper()
	if e.EventType != "STORAGE" {
		t.Errorf("EventType = %q, want STORAGE", e.EventType)
	}
	if e.Action != action {
		t.Errorf("Action = %s, want %s", e.Action, action)
	}
	if e.Status != status {
		t.Errorf("Status = %s, want %s", e.Status, status)
	}
	if e.TargetID != key {
		t.Errorf("TargetID = %q, want %q", e.TargetID, key)
	}
}
