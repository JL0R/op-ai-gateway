// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"testing"
)

func TestDocumentOmitsAreasWhenFilesOff(t *testing.T) {
	e := newAreaEnv(t)
	area, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := e.svc.AgentTransferDocument(e.ctx, "srv_files")
	if err != nil || doc.Storage == nil || len(doc.Storage.Areas) != 1 || doc.Storage.Areas[0].AreaID != area.ID {
		t.Fatalf("document areas = %+v, %v", doc.Storage, err)
	}
	// The wire names are the agent's byte for byte, and no secret rides along.
	raw, _ := json.Marshal(doc.Storage.Areas)
	var wire []map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil || len(wire) != 1 {
		t.Fatal(err)
	}
	for _, k := range []string{"area_id", "quota_bytes", "keys"} {
		if _, ok := wire[0][k]; !ok {
			t.Fatalf("grant wire %s lacks %q", raw, k)
		}
	}
	// A server whose agent does not declare area_store gets none.
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole}}
	if doc, _ := e.svc.AgentTransferDocument(e.ctx, "srv_files"); doc.Storage == nil || doc.Storage.Areas != nil {
		t.Fatalf("areas without area_store = %+v", doc.Storage)
	}
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore}}
	setFilesSetting(t, e.svc, filesEnabledKey, "false")
	doc, err = e.svc.AgentTransferDocument(e.ctx, "srv_files")
	if err != nil || doc.Storage == nil || doc.Storage.Areas != nil {
		t.Fatalf("areas with files off = %+v, %v", doc.Storage, err)
	}
	raw, _ = json.Marshal(doc.Storage)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	if _, present := m["areas"]; present {
		t.Fatalf("storage section carries areas while files are off: %s", raw)
	}
}

func TestReportRecordsUsage(t *testing.T) {
	e := newAreaEnv(t)
	area, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	var rep AgentTransferReport
	raw := `{"jobs":[],"areas":[{"area_id":"` + area.ID + `","stored_bytes":123,"chunk_count":4,"head_seq":9,"oldest_seq":1,"checkpoint_seq":5,"entries_since_checkpoint":4},{"area_id":"far_unknown","stored_bytes":1}]}`
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RecordTransferReport(e.ctx, "srv_files", rep); err != nil {
		t.Fatal(err)
	}
	got, _ := e.areas.FileAreaByID(e.ctx, area.ID)
	if got.UsedBytes != 123 || got.HeadSeq != 9 || got.EntriesSinceCheckpoint != 4 || got.UsageAt == nil || !got.UsageAt.Equal(e.now) {
		t.Fatalf("area after report = %+v", got)
	}
	// An area reported by another server is ignored.
	rep.Areas = []AgentAreaReportDTO{{AreaID: area.ID, StoredBytes: 999}}
	if _, err := e.svc.RecordTransferReport(e.ctx, "srv_other", rep); err != nil {
		t.Fatal(err)
	}
	if got, _ = e.areas.FileAreaByID(e.ctx, area.ID); got.UsedBytes != 123 {
		t.Fatalf("foreign report changed usage to %d", got.UsedBytes)
	}
	// A row that reports an error is skipped: its zeros never overwrite usage.
	rep.Areas = []AgentAreaReportDTO{{AreaID: area.ID, StoredBytes: 0, HeadSeq: 0, Error: "area.open_failed"}}
	if _, err := e.svc.RecordTransferReport(e.ctx, "srv_files", rep); err != nil {
		t.Fatal(err)
	}
	if got, _ = e.areas.FileAreaByID(e.ctx, area.ID); got.UsedBytes != 123 || got.HeadSeq != 9 {
		t.Fatalf("error row changed the area to %+v", got)
	}
	// An absent areas field is empty.
	if _, err := e.svc.RecordTransferReport(e.ctx, "srv_files", AgentTransferReport{Jobs: []AgentTransferJobReport{}}); err != nil {
		t.Fatal(err)
	}
}
