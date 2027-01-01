// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

func TestPortalWorkloadImagesRoutes(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	digest := "sha256:" + strings.Repeat("1", 64)
	meta, err := json.Marshal(routing.StorageImageMeta{
		IndexDigest: digest, IndexSize: 100, Origin: routing.StorageImageOriginUpload,
		Platforms: []routing.StorageImagePlatform{{Platform: "linux/amd64", ManifestDigest: "sha256:" + strings.Repeat("2", 64), Bytes: 10, Layers: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Routes.CreateStoragePackage(ctx, routing.StoragePackage{
		ID: "spk_img1", ServerID: env.storageServer, Kind: routing.StorageKindImage, Name: "agent-codex", Version: "2.16.1",
		ArchiveFormat: routing.StorageArchiveOCI, Source: routing.StorageSourceUpload, State: routing.StoragePackageReady,
		ImageJSON: string(meta), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var list struct {
		Data []portal.WorkloadImageDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-images", nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].Name != "agent-codex" || list.Data[0].LatestVersion != "2.16.1" || list.Data[0].Versions != 1 {
		t.Fatalf("list = %+v", list)
	}

	var detail portal.WorkloadImageDetailDTO
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-images/agent-codex", nil, http.StatusOK, &detail)
	if detail.Name != "agent-codex" || len(detail.Versions) != 1 || detail.Versions[0].Reference != "op-images.invalid/agent-codex@"+digest ||
		len(detail.Versions[0].Storage) != 1 || detail.Versions[0].Storage[0].ServerID != env.storageServer {
		t.Fatalf("detail = %+v", detail)
	}

	for _, path := range []string{"/api/portal/workload-images/unknown", "/api/portal/workload-images/Bad_Name"} {
		rec := doJSON(t, env.srv, env.owner, http.MethodGet, path, "")
		if rec.Code != http.StatusNotFound || errorCode(t, rec) != "workload_image.not_found" {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
	// A stranger reads no storage server, so the image does not exist for them.
	rec := doJSON(t, env.srv, env.stranger, http.MethodGet, "/api/portal/workload-images/agent-codex", "")
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "workload_image.not_found" {
		t.Fatalf("stranger detail = %d %s", rec.Code, rec.Body.String())
	}
	for path, want := range map[string]int{
		"/api/portal/workload-images/agent-codex/x": http.StatusNotFound,
		"/api/portal/workload-images/":              http.StatusNotFound,
	} {
		if rec := doJSON(t, env.srv, env.owner, http.MethodGet, path, ""); rec.Code != want {
			t.Fatalf("%s = %d, want %d", path, rec.Code, want)
		}
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/workload-images", "{}"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", rec.Code)
	}

	// The module guards answer before anything else.
	if err := env.settings.SetSystemSetting(ctx, "storage_enabled", "false", time.Time{}); err != nil {
		t.Fatal(err)
	}
	rec = doJSON(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-images", "")
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "storage.module_disabled" {
		t.Fatalf("storage off = %d %s", rec.Code, rec.Body.String())
	}
	setWorkloadSwitch(t, env.settings, false)
	rec = doJSON(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-images/agent-codex", "")
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "workload.module_disabled" {
		t.Fatalf("workload off = %d %s", rec.Code, rec.Body.String())
	}
}

func TestSystemSettingsWorkloadImagesRetentionInvalid(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	sysadmin := loginSession(t, env.srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, env.srv, sysadmin, "password-1")
	rec := doJSON(t, env.srv, sysadmin, http.MethodPut, "/api/system/settings", `{"workload_images_retention":0}`)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "system.workload_images_retention_invalid" {
		t.Fatalf("retention 0 = %d %s", rec.Code, rec.Body.String())
	}
}
