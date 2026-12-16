// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// enableStorageModules switches the storage module and its mirror sub-switch on in
// svc's settings store: the fixtures that exercise documents and policy families of an
// enabled module call it, since both switches are off by default.
func enableStorageModules(t *testing.T, svc *Service) {
	t.Helper()
	setStorageModules(t, svc, true, true)
}

func setStorageModules(t *testing.T, svc *Service, storage, mirror bool) {
	t.Helper()
	if svc.settings == nil {
		svc.settings = NewMemorySystemSettings()
	}
	for k, v := range map[string]bool{storageEnabledKey: storage, mirrorEnabledKey: mirror} {
		val := "false"
		if v {
			val = "true"
		}
		if err := svc.settings.SetSystemSetting(context.Background(), k, val, fixedClock()()); err != nil {
			t.Fatal(err)
		}
	}
	svc.invalidateStorageModuleFlags()
}

// readFailingSettings wraps a settings store so every read can be made to fail.
type readFailingSettings struct {
	SystemSettingsStore
	failing bool
	err     error
}

func (f *readFailingSettings) SystemSettings(ctx context.Context) (map[string]string, error) {
	if f.failing {
		return nil, f.err
	}
	return f.SystemSettingsStore.SystemSettings(ctx)
}

// failStorageModuleFlags makes svc's settings reads fail (flip the returned store's
// failing off to recover); writes and stored values stay as they were. It first
// waits for the NetBird policy passes a fixture started on their own goroutines
// (a mirror or settings write), which read svc.settings.
func failStorageModuleFlags(svc *Service) *readFailingSettings {
	svc.waitPolicySideEffects()
	flaky := &readFailingSettings{SystemSettingsStore: svc.settings, err: errors.New("settings store down"), failing: true}
	svc.settings = flaky
	svc.invalidateStorageModuleFlags()
	return flaky
}

// newModuleDocFixture serves a mirror from the storage server and hands the AI server a
// profile and the storage_target declaration, so every document part exists.
func newModuleDocFixture(t *testing.T) *mirrorDocFixture {
	t.Helper()
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	p := m.profile(t, "p1", MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	m.features[m.ai.ID] = append(m.features[m.ai.ID], AgentFeatureStorageTarget)
	return m
}

func TestTransferDocumentStorageOffDropsParts(t *testing.T) {
	m := newModuleDocFixture(t)
	setStorageModules(t, m.svc, true, true)
	if doc := m.doc(t, m.st.ID); doc.Storage == nil || doc.Storage.Mirror == nil {
		t.Fatalf("storage on: storage document = %+v, want storage and mirror parts", doc.Storage)
	}
	if doc := m.doc(t, m.ai.ID); doc.Target == nil || doc.Mirror == nil {
		t.Fatalf("storage on: ai document = %+v, want target and mirror parts", doc)
	}

	setStorageModules(t, m.svc, false, true)
	for _, id := range []string{m.st.ID, m.ai.ID} {
		if doc := m.doc(t, id); doc.Storage != nil || doc.Target != nil || doc.Mirror != nil {
			t.Fatalf("storage off: document of %s = %+v, want no parts", id, doc)
		}
	}
}

func TestTransferDocumentMirrorOffKeepsStorage(t *testing.T) {
	m := newModuleDocFixture(t)
	setStorageModules(t, m.svc, true, false)
	st := m.doc(t, m.st.ID)
	if st.Storage == nil || st.Storage.Mirror != nil {
		t.Fatalf("storage document = %+v, want storage without mirror", st.Storage)
	}
	ai := m.doc(t, m.ai.ID)
	if ai.Target == nil || ai.Mirror != nil {
		t.Fatalf("ai document = %+v, want target without mirror", ai)
	}
}

func TestTransferDocumentMirrorOnStorageOff(t *testing.T) {
	m := newModuleDocFixture(t)
	setStorageModules(t, m.svc, false, true)
	for _, id := range []string{m.st.ID, m.ai.ID, m.both.ID} {
		if doc := m.doc(t, id); doc.Storage != nil || doc.Target != nil || doc.Mirror != nil {
			t.Fatalf("document of %s = %+v, want no parts (mirror needs the master)", id, doc)
		}
	}
}

func TestTransferDocumentFlagReadErrorFails(t *testing.T) {
	m := newModuleDocFixture(t)
	flaky := failStorageModuleFlags(m.svc)
	doc, err := m.svc.AgentTransferDocument(m.e.ctx, m.st.ID)
	if !errors.Is(err, flaky.err) || doc.ETag != "" || doc.Storage != nil {
		t.Fatalf("doc = %+v, err = %v, want the read error and no document", doc, err)
	}
}

func TestStoragePoliciesEmptyWhenModuleOff(t *testing.T) {
	e := newStoragePolicyEnv(t, "a")
	e.job("j1", "a", routing.StorageJobRunning, 0)
	seedStoragePolicy(e.fake, "pol-st", "st", storageRule{SourceGroupID: "g-a", DestGroupID: "g-st", Port: "7443"})
	setStorageModules(t, e.svc, true, true)
	e.svc.reconcileStoragePolicies(e.ctx)
	if e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("modules on: the matching policy was deleted")
	}

	flaky := failStorageModuleFlags(e.svc)
	e.svc.reconcileStoragePolicies(e.ctx)
	if e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("a flags read error deleted the managed policy")
	}

	flaky.failing = false
	setStorageModules(t, e.svc, false, true)
	e.svc.reconcileStoragePolicies(e.ctx)
	if !e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("storage off left the managed policy")
	}

	setStorageModules(t, e.svc, true, true)
	e.svc.reconcileStoragePolicies(e.ctx)
	if e.fake.createdPolicyByName(StoragePolicyPrefix+"st") == nil {
		t.Fatal("storage back on did not recreate the managed policy")
	}
}

func TestMirrorPoliciesEmptyWhenModuleOff(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	e.serve("st", "src-a")
	e.identity("a", routing.MirrorIdentityAI, "p-src-a")
	e.identity("st", routing.MirrorIdentityStorage, "")
	seedMirrorPolicy(e.fake, "pol-m", "st", storageRule{SourceGroupID: "g-a", DestGroupID: "g-st", Port: "7443"})
	setStorageModules(t, e.svc, true, true)
	e.reconcile()
	if e.fake.wasPolicyDeleted("pol-m") {
		t.Fatal("modules on: the matching policy was deleted")
	}

	flaky := failStorageModuleFlags(e.svc)
	e.reconcile()
	if e.fake.wasPolicyDeleted("pol-m") {
		t.Fatal("a flags read error deleted the managed policy")
	}

	flaky.failing = false
	setStorageModules(t, e.svc, true, false)
	e.reconcile()
	if !e.fake.wasPolicyDeleted("pol-m") {
		t.Fatal("mirror off left the managed policy")
	}

	setStorageModules(t, e.svc, true, true)
	e.reconcile()
	if e.fake.createdPolicyByName(MirrorPolicyPrefix+"st") == nil {
		t.Fatal("mirror back on did not recreate the managed policy")
	}
}
