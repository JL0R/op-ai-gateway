// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/auth"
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

// rolloutRecordingPortal is the real portal with WorkloadImageRollout's
// confirmed call recorded and answered with a queued job.
type rolloutRecordingPortal struct {
	portal.API
	name, version string
	req           portal.ImageRolloutRequest
	confirmed     bool
}

func (p *rolloutRecordingPortal) WorkloadImageRollout(ctx context.Context, token auth.Token, name, version string, req portal.ImageRolloutRequest, confirm bool) ([]portal.ImageRolloutTargetDTO, error) {
	if !confirm {
		return p.API.WorkloadImageRollout(ctx, token, name, version, req, confirm)
	}
	p.name, p.version, p.req, p.confirmed = name, version, req, true
	return []portal.ImageRolloutTargetDTO{{ServerID: req.ServerIDs[0], ServerName: "wl", Platform: "linux/amd64", Bytes: 10, Eligible: true, JobID: "sjb_rollout"}}, nil
}

func TestPortalWorkloadImageRollouts(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	meta, err := json.Marshal(routing.StorageImageMeta{
		IndexDigest: "sha256:" + strings.Repeat("1", 64), IndexSize: 100, Origin: routing.StorageImageOriginUpload,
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
	const path = "/api/portal/workload-images/agent-codex/versions/2.16.1/rollouts"

	// The preview: the workload server's agent is offline.
	var preview struct {
		Data []portal.ImageRolloutTargetDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, path, map[string]any{"server_ids": []string{"srv_wl"}}, http.StatusOK, &preview)
	if len(preview.Data) != 1 || preview.Data[0].ServerID != "srv_wl" || preview.Data[0].Eligible || preview.Data[0].Reason != portal.ImageReasonServerOffline || preview.Data[0].JobID != "" {
		t.Fatalf("preview = %+v", preview)
	}

	// ?confirm=1 reaches the portal as a confirmed rollout and answers the jobs.
	rec := &rolloutRecordingPortal{API: env.srv.Portal}
	env.srv.Portal = rec
	var confirmed struct {
		Data []portal.ImageRolloutTargetDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, path+"?confirm=1", map[string]any{"server_ids": []string{"srv_wl"}}, http.StatusOK, &confirmed)
	if !rec.confirmed || rec.name != "agent-codex" || rec.version != "2.16.1" || len(rec.req.ServerIDs) != 1 ||
		len(confirmed.Data) != 1 || confirmed.Data[0].JobID != "sjb_rollout" {
		t.Fatalf("confirmed = %+v, recorded %+v", confirmed, rec)
	}

	for _, c := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{http.MethodPost, "/api/portal/workload-images/agent-codex/versions/9.9.9/rollouts", `{"server_ids":["srv_wl"]}`, http.StatusNotFound, "workload_image.not_found"},
		{http.MethodPost, "/api/portal/workload-images/unknown/versions/2.16.1/rollouts", `{"server_ids":["srv_wl"]}`, http.StatusNotFound, "workload_image.not_found"},
		{http.MethodPost, path, `{"server_ids":` + rolloutServerIDs(33) + `}`, http.StatusBadRequest, "workload_image.rollout_invalid"},
		{http.MethodPost, path, `{"server_ids":[]}`, http.StatusBadRequest, "workload_image.rollout_invalid"},
		{http.MethodPost, path, `{"server_ids":"srv_wl"}`, http.StatusBadRequest, "request.invalid_json"},
		{http.MethodGet, path, "", http.StatusMethodNotAllowed, "request.method_not_allowed"},
	} {
		rec := doJSON(t, env.srv, env.owner, c.method, c.path, c.body)
		if rec.Code != c.status || errorCode(t, rec) != c.code {
			t.Fatalf("%s %s %s = %d %s", c.method, c.path, c.body, rec.Code, rec.Body.String())
		}
	}
}

// rolloutServerIDs is a JSON array of n distinct server ids.
func rolloutServerIDs(n int) string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("srv_%02d", i)
	}
	raw, _ := json.Marshal(ids)
	return string(raw)
}

func TestNewWiresStorageJobProgressLookup(t *testing.T) {
	var lookup func(string) (portal.StorageJobProgressDTO, bool)
	srv := New(ServerDeps{SetStorageJobProgressLookup: func(fn func(string) (portal.StorageJobProgressDTO, bool)) { lookup = fn }})
	if lookup == nil {
		t.Fatal("New did not hand over the progress lookup")
	}
	srv.storageProgress.Set("srv_wl", portal.AgentTransferJobReport{JobID: "sjb_1", Phase: "transferring", BytesDone: 5, BytesTotal: 10}, time.Now())
	if p, ok := lookup("sjb_1"); !ok || p.Phase != "transferring" || p.BytesDone != 5 || p.BytesTotal != 10 {
		t.Fatalf("lookup = %+v %v", p, ok)
	}
	if _, ok := lookup("sjb_2"); ok {
		t.Fatal("an unknown job has progress")
	}
}

func TestPortalWorkloadImageSwitchRoutes(t *testing.T) {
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
	if err := env.srv.Routes.CreateWorkloadContainer(ctx, routing.WorkloadContainer{
		ID: "ctr_sw", Slug: "app-sw", Name: "App", ServerID: "srv_wl", Image: endpointContainerImage, MemoryMB: 256,
		Mode: routing.WorkloadModeManual, WorkloadType: routing.WorkloadTypeGeneric, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var choices struct {
		Data []portal.WorkloadImageChoiceDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-image-choices", nil, http.StatusOK, &choices)
	if len(choices.Data) != 1 || choices.Data[0].Name != "agent-codex" || len(choices.Data[0].Versions) != 1 ||
		choices.Data[0].Versions[0].Reference != "op-images.invalid/agent-codex@"+digest || !choices.Data[0].Versions[0].Latest {
		t.Fatalf("choices = %+v", choices)
	}

	const path = "/api/portal/workload-images/switches"
	body := map[string]any{"definition_ids": []string{"ctr_sw"}, "name": "agent-codex"}
	// The preview: the workload server's agent is offline, so the target is
	// not ready there and the switch would wait.
	var preview struct {
		Data []portal.ImageSwitchPreviewDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, path, body, http.StatusOK, &preview)
	if len(preview.Data) != 1 || preview.Data[0].DefinitionID != "ctr_sw" || preview.Data[0].ReadyOnServer ||
		preview.Data[0].WaitReason != portal.ImageReasonNotReadyOnServer || preview.Data[0].ToVersion != "2.16.1" {
		t.Fatalf("preview = %+v", preview)
	}
	if open, _ := env.srv.Routes.OpenWorkloadImageSwitches(ctx); len(open) != 0 {
		t.Fatalf("a preview recorded %+v", open)
	}
	// ?confirm=1 records the switch, queued until the image is ready.
	var applied struct {
		Data []portal.WorkloadImageSwitchDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, path+"?confirm=1", body, http.StatusOK, &applied)
	if len(applied.Data) != 1 || applied.Data[0].State != routing.WorkloadImageSwitchQueued || applied.Data[0].Mode != routing.WorkloadImageSwitchMove {
		t.Fatalf("applied = %+v", applied)
	}
	id := applied.Data[0].ID
	// A switch waiting for idle whose image is not ready: "switch now" refuses.
	if err := env.srv.Routes.CreateWorkloadImageSwitch(ctx, routing.WorkloadImageSwitch{
		ID: "wis_waiting", ContainerID: "ctr_sw", ServerID: "srv_wl", ImageName: "agent-codex", FromImage: endpointContainerImage,
		ToImage: "op-images.invalid/agent-codex@" + digest, Mode: routing.WorkloadImageSwitchAuto, State: routing.WorkloadImageSwitchWaitingIdle,
		InitiatedBy: "system:image-rollout", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{http.MethodPost, path + "/" + id + "/rollback", "", http.StatusConflict, "workload_image.rollback_not_latest"},
		{http.MethodPost, path + "/" + id + "/force", "", http.StatusConflict, "workload_image.switch_not_waiting"},
		{http.MethodPost, path + "/wis_waiting/force", "", http.StatusConflict, portal.ImageReasonNotReadyOnServer},
		{http.MethodPost, path + "/wis_unknown/rollback", "", http.StatusNotFound, "workload_image.switch_not_found"},
		{http.MethodPost, path + "/wis_unknown/force", "", http.StatusNotFound, "workload_image.switch_not_found"},
		{http.MethodPost, path, `{"definition_ids":["ctr_missing"],"name":"agent-codex"}`, http.StatusNotFound, "container.not_found"},
		{http.MethodPost, path, `{"definition_ids":[],"name":"agent-codex"}`, http.StatusBadRequest, "workload_image.switch_invalid"},
		{http.MethodPost, path, `{"definition_ids":["ctr_sw"],"name":"agent-codex","to_version":"9.9.9"}`, http.StatusNotFound, "workload_image.not_found"},
		{http.MethodPost, path, `{"definition_ids":"ctr_sw"}`, http.StatusBadRequest, "request.invalid_json"},
		// A GET of …/switches is the image detail: no image has that name, and
		// neither has "choices" (the picker has its own route).
		{http.MethodGet, path, "", http.StatusNotFound, "workload_image.not_found"},
		{http.MethodGet, "/api/portal/workload-images/choices", "", http.StatusNotFound, "workload_image.not_found"},
		{http.MethodGet, path + "/" + id + "/rollback", "", http.StatusMethodNotAllowed, "request.method_not_allowed"},
		{http.MethodPost, "/api/portal/workload-image-choices", "{}", http.StatusMethodNotAllowed, "request.method_not_allowed"},
	} {
		rec := doJSON(t, env.srv, env.owner, c.method, c.path, c.body)
		if rec.Code != c.status || errorCode(t, rec) != c.code {
			t.Fatalf("%s %s %s = %d %s", c.method, c.path, c.body, rec.Code, rec.Body.String())
		}
	}
	// A stranger manages no definition: the switch does not exist for them.
	rec := doJSON(t, env.srv, env.stranger, http.MethodPost, path+"/"+id+"/rollback", "")
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "workload_image.switch_not_found" {
		t.Fatalf("stranger rollback = %d %s", rec.Code, rec.Body.String())
	}
	// The choices need the workload module only.
	if err := env.settings.SetSystemSetting(ctx, "storage_enabled", "false", time.Time{}); err != nil {
		t.Fatal(err)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-image-choices", nil, http.StatusOK, &choices)
	if len(choices.Data) != 0 {
		t.Fatalf("choices with storage off = %+v", choices)
	}
	setWorkloadSwitch(t, env.settings, false)
	rec = doJSON(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-image-choices", "")
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "workload.module_disabled" {
		t.Fatalf("workload off = %d %s", rec.Code, rec.Body.String())
	}
}

// importRequestPortal is the real portal with RequestReferenceImageImport
// recorded and accepted.
type importRequestPortal struct {
	portal.API
	requested []string
}

func (p *importRequestPortal) RequestReferenceImageImport(_ context.Context, token auth.Token) error {
	p.requested = append(p.requested, token.UserID)
	return nil
}

func TestPortalWorkloadImageImportRoutes(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	const path = "/api/portal/workload-image-imports"

	// No storage server is marked and there is more than one: the owner of
	// one learns why, a stranger sees only the switch.
	var dto portal.WorkloadImageImportsDTO
	doGroupReq(t, env.srv, env.owner, http.MethodGet, path, nil, http.StatusOK, &dto)
	if !dto.AutoImport || dto.Problem != portal.ImageReasonNoStorageServer || dto.CanImport || len(dto.Images) != 0 || dto.Servers == nil {
		t.Fatalf("imports = %+v", dto)
	}
	var strangerDTO portal.WorkloadImageImportsDTO
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, path, nil, http.StatusOK, &strangerDTO)
	if !strangerDTO.AutoImport || strangerDTO.Problem != "" || strangerDTO.BuiltAt != "" || len(strangerDTO.Images) != 0 || len(strangerDTO.Servers) != 0 {
		t.Fatalf("stranger imports = %+v", strangerDTO)
	}
	for _, c := range []struct {
		who    *http.Cookie
		method string
		status int
		code   string
	}{
		{env.owner, http.MethodPost, http.StatusConflict, portal.ImageReasonNoStorageServer},
		{env.stranger, http.MethodPost, http.StatusForbidden, "storage.manage_forbidden"},
		{env.owner, http.MethodPut, http.StatusMethodNotAllowed, "request.method_not_allowed"},
	} {
		rec := doJSON(t, env.srv, c.who, c.method, path, "")
		if rec.Code != c.status || errorCode(t, rec) != c.code {
			t.Fatalf("%s = %d %s", c.method, rec.Code, rec.Body.String())
		}
	}
	// The old path under the catalog is an image's detail again.
	if rec := doJSON(t, env.srv, env.owner, http.MethodGet, pathPortalWorkloadImages+"/imports", ""); rec.Code != http.StatusNotFound ||
		errorCode(t, rec) != "workload_image.not_found" {
		t.Fatalf("image named imports = %d %s", rec.Code, rec.Body.String())
	}

	// An accepted request answers 202 (the streams run in the background).
	rec := &importRequestPortal{API: env.srv.Portal}
	env.srv.Portal = rec
	if got := doJSON(t, env.srv, env.owner, http.MethodPost, path, ""); got.Code != http.StatusAccepted || len(rec.requested) != 1 || rec.requested[0] != "usr_owner" {
		t.Fatalf("POST = %d %s, requested %v", got.Code, got.Body.String(), rec.requested)
	}
	env.srv.Portal = rec.API

	// The module guards answer first.
	if err := env.settings.SetSystemSetting(context.Background(), "storage_enabled", "false", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := doJSON(t, env.srv, env.owner, http.MethodGet, path, ""); got.Code == http.StatusOK {
		t.Fatalf("GET with the storage module off = %d", got.Code)
	}
}

func TestPortalStorageServerWorkloadImagesToggle(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	ctx := context.Background()
	path := "/api/portal/storage-servers/" + env.storageServer + "/workload-images"

	if rec := doJSON(t, env.srv, env.owner, http.MethodPut, path, `{"enabled":true}`); rec.Code != http.StatusNoContent {
		t.Fatalf("enable = %d %s", rec.Code, rec.Body.String())
	}
	if srv, err := env.srv.Routes.AIServerByID(ctx, env.storageServer); err != nil || !srv.StorageWorkloadImages {
		t.Fatalf("after enable = %+v, %v", srv.StorageWorkloadImages, err)
	}
	for _, c := range []struct {
		who    *http.Cookie
		method string
		body   string
		status int
		code   string
	}{
		{env.owner, http.MethodPut, `{}`, http.StatusBadRequest, "request.invalid_json"},
		{env.owner, http.MethodPut, `{"enabled":"yes"}`, http.StatusBadRequest, "request.invalid_json"},
		{env.owner, http.MethodGet, "", http.StatusMethodNotAllowed, "request.method_not_allowed"},
		{env.stranger, http.MethodPut, `{"enabled":false}`, http.StatusNotFound, "server.not_found"},
	} {
		rec := doJSON(t, env.srv, c.who, c.method, path, c.body)
		if rec.Code != c.status || errorCode(t, rec) != c.code {
			t.Fatalf("%s %s = %d %s", c.method, c.body, rec.Code, rec.Body.String())
		}
	}
	// A storage reader who may not manage the server is refused by the
	// manage right this route enforces (final review B-M3).
	viewer := newStorageEndpointEnvOn(t, env.rolesEndpointEnv).viewer
	if rec := doJSON(t, env.srv, viewer, http.MethodPut, path, `{"enabled":false}`); rec.Code != http.StatusForbidden ||
		errorCode(t, rec) != "storage.manage_forbidden" {
		t.Fatalf("reader disable = %d %s", rec.Code, rec.Body.String())
	}
	if srv, _ := env.srv.Routes.AIServerByID(ctx, env.storageServer); !srv.StorageWorkloadImages {
		t.Fatal("a refused request changed the mark")
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodPut, path, `{"enabled":false}`); rec.Code != http.StatusNoContent {
		t.Fatalf("disable = %d %s", rec.Code, rec.Body.String())
	}
	if srv, _ := env.srv.Routes.AIServerByID(ctx, env.storageServer); srv.StorageWorkloadImages {
		t.Fatal("the mark survived the disable")
	}
}

// problemActionPortal is the real portal with the problem actions recorded
// and accepted.
type problemActionPortal struct {
	portal.API
	retried, dismissed []string
}

func (p *problemActionPortal) RetryWorkloadImageProblem(_ context.Context, _ auth.Token, key string) error {
	p.retried = append(p.retried, key)
	return nil
}

func (p *problemActionPortal) DismissWorkloadImageProblem(_ context.Context, _ auth.Token, key string) error {
	p.dismissed = append(p.dismissed, key)
	return nil
}

func TestPortalWorkloadImageProblemsRoutes(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	const path = "/api/portal/workload-image-problems"

	// No storage server is marked and there are several: the owner of one
	// sees the problem, which offers no action; a stranger sees nothing.
	var list struct {
		Data []portal.WorkloadImageProblemDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, path, nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].Kind != portal.ProblemKindNoImageStorage || list.Data[0].Code != portal.ImageReasonNoStorageServer ||
		list.Data[0].Actions == nil || len(list.Data[0].Actions) != 0 || list.Data[0].Remedy == "" {
		t.Fatalf("problems = %+v", list)
	}
	key := list.Data[0].Key
	if !strings.Contains(key, "|") {
		t.Fatalf("key = %q", key)
	}
	var strangers struct {
		Data []portal.WorkloadImageProblemDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, path, nil, http.StatusOK, &strangers)
	if strangers.Data == nil || len(strangers.Data) != 0 {
		t.Fatalf("stranger problems = %+v", strangers)
	}

	for _, c := range []struct {
		method, path string
		status       int
		code         string
	}{
		{http.MethodPost, path + "/" + url.PathEscape(key) + "/retry", http.StatusConflict, "workload_image.problem_action_unavailable"},
		{http.MethodPost, path + "/" + url.PathEscape(key) + "/dismiss", http.StatusConflict, "workload_image.problem_action_unavailable"},
		{http.MethodPost, path + "/" + url.PathEscape("copy_failed|srv_wl|sha256:1|copy.x|sjb_1") + "/retry", http.StatusNotFound, "workload_image.problem_not_found"},
		{http.MethodGet, path + "/" + url.PathEscape(key) + "/retry", http.StatusMethodNotAllowed, "request.method_not_allowed"},
		{http.MethodPost, path, http.StatusMethodNotAllowed, "request.method_not_allowed"},
	} {
		rec := doJSON(t, env.srv, env.owner, c.method, c.path, "")
		if rec.Code != c.status || errorCode(t, rec) != c.code {
			t.Fatalf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	for _, p := range []string{path + "/" + url.PathEscape(key), path + "/" + url.PathEscape(key) + "/other"} {
		if rec := doJSON(t, env.srv, env.owner, http.MethodPost, p, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("POST %s = %d %s", p, rec.Code, rec.Body.String())
		}
	}

	// The handler unescapes the key; both actions answer 204.
	rec := &problemActionPortal{API: env.srv.Portal}
	env.srv.Portal = rec
	want := "auto_rollback|srv_wl|sha256:" + strings.Repeat("1", 64) + "|crashed|wis_1"
	for _, action := range []string{"dismiss", "retry"} {
		if got := doJSON(t, env.srv, env.owner, http.MethodPost, path+"/"+url.PathEscape(want)+"/"+action, ""); got.Code != http.StatusNoContent {
			t.Fatalf("%s = %d %s", action, got.Code, got.Body.String())
		}
	}
	if len(rec.dismissed) != 1 || rec.dismissed[0] != want || len(rec.retried) != 1 || rec.retried[0] != want {
		t.Fatalf("dismissed %v, retried %v; want %q", rec.dismissed, rec.retried, want)
	}
	env.srv.Portal = rec.API

	// The route does not shadow an image named problems.
	if got := doJSON(t, env.srv, env.owner, http.MethodGet, pathPortalWorkloadImages+"/problems", ""); got.Code != http.StatusNotFound ||
		errorCode(t, got) != "workload_image.not_found" {
		t.Fatalf("image named problems = %d %s", got.Code, got.Body.String())
	}

	// The module guards answer first.
	if err := env.settings.SetSystemSetting(context.Background(), "storage_enabled", "false", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := doJSON(t, env.srv, env.owner, http.MethodGet, path, ""); got.Code != http.StatusConflict || errorCode(t, got) != "storage.module_disabled" {
		t.Fatalf("GET with the storage module off = %d %s", got.Code, got.Body.String())
	}
}
