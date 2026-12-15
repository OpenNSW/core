// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"fmt"

	"github.com/OpenNSW/core/artifact"

	nswaudit "github.com/OpenNSW/core/platform/audit"
	"github.com/OpenNSW/core/platform/catalog"
	nswstorage "github.com/OpenNSW/core/platform/storage"
	"github.com/OpenNSW/core/platform/storage/fileaccess"
	"github.com/OpenNSW/core/platform/storage/filetoken"
	"github.com/OpenNSW/core/platform/tasks"
)

func newFileAccess(cfg nswstorage.Config) (*fileaccess.Access, error) {
	keys, err := filetoken.ParseKeyset(cfg.TokenKeyset)
	if err != nil {
		return nil, fmt.Errorf("storage.tokenKeyset: %w", err)
	}
	codec, err := filetoken.NewCodec(keys, nil)
	if err != nil {
		return nil, err
	}
	return fileaccess.New(codec, cfg.TokenTTL())
}

func newFileHandler(stack *nswstorage.Stack, refs nswstorage.FileRefs, auditor nswaudit.Auditor) *nswstorage.FileHandler {
	return nswstorage.NewFileHandler(stack.Service, refs,
		nswstorage.WithUploads(stack.Uploads),
		nswstorage.WithMachineUploads(stack.MachineUploads),
		nswstorage.WithAuditor(auditor),
	)
}

func taskFileBinding(cfg nswstorage.Config, refs tasks.FileRefs, artifacts *artifact.Set) *tasks.FileBinding {
	var opts []tasks.FileBindingOption
	if cfg.IsProxy() {
		opts = append(opts, tasks.WithHashedAuditValues())
	}
	return tasks.NewFileBinding(refs, stepNamespace(artifacts), tasks.RenderConfigs(artifacts), opts...)
}

// internalUploadTypesByClient turns storage.allowedInternalUploadTypes, keyed
// by a client's logical catalog name, into allowed types by client ID.
func internalUploadTypesByClient(cfg nswstorage.Config, cat *catalog.Catalog) (map[string][]string, error) {
	if cfg.IsProxy() {
		return nil, nil
	}
	byClientID := make(map[string][]string, len(cfg.AllowedInternalUploadTypes))
	for name, types := range cfg.AllowedInternalUploadTypes {
		clientID, ok := cat.Clients[name]
		if !ok {
			return nil, fmt.Errorf("storage.allowedInternalUploadTypes: %q is not a client in the catalog", name)
		}
		byClientID[clientID] = types
	}
	return byClientID, nil
}
