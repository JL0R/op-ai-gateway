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

// newGitHubEndpointEnv is the Hugging Face environment with a binaries
// directory and an agent declaring storage_github and storage_versions.
func newGitHubEndpointEnv(t *testing.T) storageEndpointEnv {
	t.Helper()
	env := newHFEndpointEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	env.srv.AgentFeatures.Set(env.storageServer, []string{portal.AgentFeatureStorageRole, portal.AgentFeatureStorageVersions, portal.AgentFeatureStorageGitHub})
	caps, _ := json.Marshal(portal.StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 1})
	s := string(caps)
	if err := env.srv.Routes.UpsertTransferCapabilities(ctx, env.storageServer, &s, nil, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Routes.InsertTelemetrySample(ctx, routing.TelemetrySample{
		ServerID: env.storageServer, ReportedAt: now,
		Disks: []routing.DiskSample{{Volume: "/data", Dirs: []string{"storage_binaries", "storage_models"}, TotalBytes: 1 << 40, FreeBytes: 1 << 39}},
	}); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestGitHubSourceEndpoints(t *testing.T) {
	env := newGitHubEndpointEnv(t)
	base := "/api/portal/storage-servers/" + env.storageServer + "/github/sources"

	var src portal.GitHubSourceDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base, portal.GitHubSourceRequest{Repo: "ggml-org/llama.cpp"}, http.StatusCreated, &src)
	if src.ID == "" || src.Mode != routing.GitHubModeManual {
		t.Fatalf("source = %+v", src)
	}
	rec := doGroupReqRecorder(t, env.srv, env.owner, http.MethodPost, base, portal.GitHubSourceRequest{Repo: "a", Mode: "x"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "storage.github_source_invalid") {
		t.Fatalf("invalid source = %d %s", rec.Code, rec.Body.String())
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base, portal.GitHubSourceRequest{Repo: "ggml-org/llama.cpp"}, http.StatusConflict, nil)
	doGroupReq(t, env.srv, env.viewer, http.MethodGet, base, nil, http.StatusForbidden, nil)
	doGroupReq(t, env.srv, env.other, http.MethodGet, base, nil, http.StatusNotFound, nil)

	var list struct {
		Data []portal.GitHubSourceDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base, nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].ID != src.ID {
		t.Fatalf("sources = %+v", list)
	}
	var upd portal.GitHubSourceDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPut, base+"/"+src.ID, portal.GitHubSourceRequest{Mode: routing.GitHubModeNotify}, http.StatusOK, &upd)
	if upd.Mode != routing.GitHubModeNotify {
		t.Fatalf("updated = %+v", upd)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPut, base+"/gsr_nope", portal.GitHubSourceRequest{}, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, base+"/"+src.ID, nil, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base, nil, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/"+src.ID, nil, http.StatusNoContent, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/"+src.ID, nil, http.StatusNotFound, nil)

	// An agent without storage_github cannot get a source.
	env.srv.AgentFeatures.Set(env.storageServer, []string{portal.AgentFeatureStorageRole})
	rec = doGroupReqRecorder(t, env.srv, env.owner, http.MethodPost, base, portal.GitHubSourceRequest{Repo: "a/b"})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "storage.agent_too_old") || !strings.Contains(rec.Body.String(), "GitHub") {
		t.Fatalf("source on an old agent = %d %s", rec.Code, rec.Body.String())
	}
}

func TestGitHubListingAndImportEndpoints(t *testing.T) {
	env := newGitHubEndpointEnv(t)
	base := "/api/portal/storage-servers/" + env.storageServer + "/github"

	var listing portal.GitHubListingDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/listings", portal.GitHubListingRequest{Repo: "ggml-org/llama.cpp"}, http.StatusCreated, &listing)
	if listing.State != portal.GitHubListingPending || listing.RequestID == "" {
		t.Fatalf("listing = %+v", listing)
	}
	doGroupReq(t, env.srv, env.viewer, http.MethodPost, base+"/listings", portal.GitHubListingRequest{Repo: "ggml-org/llama.cpp"}, http.StatusForbidden, nil)
	doc, err := env.srv.Portal.AgentTransferDocument(context.Background(), env.storageServer)
	if err != nil || doc.Storage == nil || len(doc.Storage.GitHubLists) != 1 || doc.Storage.GitHubLists[0].ID != listing.RequestID {
		t.Fatalf("document = %+v, %v", doc, err)
	}
	importReq := portal.GitHubImportRequest{RequestID: listing.RequestID, Tag: "b13335", Assets: []portal.GitHubAssetChoice{{
		AssetID: 7, Name: "llama", Version: "b13335", Variant: "vulkan", Platform: "linux-x86_64",
	}}}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/imports", importReq, http.StatusConflict, nil) // still pending

	rep, _ := json.Marshal(portal.AgentTransferReport{GitHubLists: []portal.AgentGitHubListResult{{
		ID: listing.RequestID, Releases: []portal.AgentGitHubReleaseDTO{{
			Tag: "b13335", PublishedAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
			Assets: []portal.AgentGitHubAssetDTO{{ID: 7, Name: "llama-b13335-bin-ubuntu-vulkan-x64.tar.gz", Size: 10, SHA256: strings.Repeat("a", 64)}},
		}},
	}}})
	if err := env.srv.ingestTransferReport(context.Background(), env.storageServer, rep); err != nil {
		t.Fatal(err)
	}
	rec := doGroupReqRecorder(t, env.srv, env.owner, http.MethodGet, base+"/listings/"+listing.RequestID, nil)
	var ready portal.GitHubListingDTO
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &ready) != nil || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET listing = %d %s", rec.Code, rec.Body.String())
	}
	if ready.State != portal.GitHubListingReady || len(ready.Releases) != 1 || !ready.Releases[0].Assets[0].Importable || !ready.Releases[0].Assets[0].Guess.Complete {
		t.Fatalf("ready listing = %+v", ready)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/listings/ghl_nope", nil, http.StatusGone, nil)

	var jobs struct {
		Data []portal.StorageJobDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/imports", importReq, http.StatusCreated, &jobs)
	if len(jobs.Data) != 1 || jobs.Data[0].Kind != routing.StorageJobGitHubImport || jobs.Data[0].State != routing.StorageJobRunning {
		t.Fatalf("import jobs = %+v", jobs)
	}
	rec = doGroupReqRecorder(t, env.srv, env.owner, http.MethodPost, base+"/imports", portal.GitHubImportRequest{RequestID: listing.RequestID, Tag: "nope"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "storage.github_import_invalid") {
		t.Fatalf("invalid import = %d %s", rec.Code, rec.Body.String())
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/imports", nil, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/nope", nil, http.StatusNotFound, nil)
}
