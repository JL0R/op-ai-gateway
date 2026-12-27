package config

import (
	"strings"
	"testing"
)

func loadVM(t *testing.T, body string, env map[string]string) (Config, error) {
	t.Helper()
	path := writeConfig(t, body)
	return Load([]string{"-config", path}, func(k string) string { return env[k] })
}

const vmBase = `"gateway_url":"https://g.example","token":"t"`

func TestWorkloadVMDefaults(t *testing.T) {
	cfg, err := loadVM(t, `{`+vmBase+`,"runtime_cache":"server-agent-runtime.cache.json"}`, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.WorkloadVMScratchMB != 512 || cfg.WorkloadVMOverheadMB != 96 || cfg.WorkloadVMRootfsMaxMB != 8192 {
		t.Errorf("sizes = %d/%d/%d, want 512/96/8192", cfg.WorkloadVMScratchMB, cfg.WorkloadVMOverheadMB, cfg.WorkloadVMRootfsMaxMB)
	}
	if cfg.WorkloadVMGuestDir != "/usr/lib/op-ai-server-agent/guest" {
		t.Errorf("WorkloadVMGuestDir = %q", cfg.WorkloadVMGuestDir)
	}
	if cfg.WorkloadVMDir != filepathJoinDir(cfg.RuntimeCachePath, "vm") {
		t.Errorf("WorkloadVMDir = %q, want the runtime cache dir + /vm", cfg.WorkloadVMDir)
	}
	if cfg.WorkloadRequireVM {
		t.Error("WorkloadRequireVM defaults to true")
	}
}

func filepathJoinDir(file, name string) string {
	i := strings.LastIndex(file, "/")
	return file[:i] + "/" + name
}

func TestWorkloadVMDirFollowsRuntimeCache(t *testing.T) {
	cfg, err := loadVM(t, `{`+vmBase+`,"runtime_cache":"/var/lib/op-agent/c.json"}`, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.WorkloadVMDir != "/var/lib/op-agent/vm" {
		t.Errorf("WorkloadVMDir = %q, want /var/lib/op-agent/vm", cfg.WorkloadVMDir)
	}
	cfg, err = loadVM(t, `{`+vmBase+`,"runtime_cache":"/var/lib/op-agent/c.json","workload_vm_dir":"/srv/vm"}`, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.WorkloadVMDir != "/srv/vm" {
		t.Errorf("WorkloadVMDir = %q, want the explicit /srv/vm", cfg.WorkloadVMDir)
	}
}

func TestWorkloadVMEnvOverridesFile(t *testing.T) {
	file := `{` + vmBase + `,"workload_require_vm":false,"workload_vm_dir":"/file/vm","workload_vm_guest_dir":"/file/guest",` +
		`"workload_vm_scratch_mb":100,"workload_vm_overhead_mb":10,"workload_vm_rootfs_max_mb":200}`
	env := map[string]string{
		"OP_AGENT_WORKLOAD_REQUIRE_VM":       "true",
		"OP_AGENT_WORKLOAD_VM_DIR":           "/env/vm",
		"OP_AGENT_WORKLOAD_VM_GUEST_DIR":     "/env/guest",
		"OP_AGENT_WORKLOAD_VM_SCRATCH_MB":    "300",
		"OP_AGENT_WORKLOAD_VM_OVERHEAD_MB":   "20",
		"OP_AGENT_WORKLOAD_VM_ROOTFS_MAX_MB": "400",
	}
	cfg, err := loadVM(t, file, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.WorkloadRequireVM || cfg.WorkloadVMDir != "/env/vm" || cfg.WorkloadVMGuestDir != "/env/guest" ||
		cfg.WorkloadVMScratchMB != 300 || cfg.WorkloadVMOverheadMB != 20 || cfg.WorkloadVMRootfsMaxMB != 400 {
		t.Errorf("env did not win: %+v", cfg)
	}
	cfg, err = loadVM(t, file, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.WorkloadVMDir != "/file/vm" || cfg.WorkloadVMScratchMB != 100 || cfg.WorkloadVMGuestDir != "/file/guest" {
		t.Errorf("file values lost: %+v", cfg)
	}
}

func TestWorkloadVMDirMustBeAbsolute(t *testing.T) {
	_, err := loadVM(t, `{`+vmBase+`,"workload_allow_qemu":true,"workload_vm_dir":"vm"}`, nil)
	if err == nil || !strings.Contains(err.Error(), "workload_vm_dir") {
		t.Fatalf("err = %v, want one naming workload_vm_dir", err)
	}
}

func TestWorkloadVMDirTooLong(t *testing.T) {
	dir := func(n int) string { return "/" + strings.Repeat("a", n-1) }
	_, err := loadVM(t, `{`+vmBase+`,"workload_allow_qemu":true,"workload_vm_dir":"`+dir(65)+`"}`, nil)
	if err == nil || !strings.Contains(err.Error(), "workload_vm_dir must be at most 64 bytes") {
		t.Fatalf("err = %v, want the 64-byte error", err)
	}
	if _, err := loadVM(t, `{`+vmBase+`,"workload_allow_qemu":true,"workload_vm_dir":"`+dir(64)+`"}`, nil); err != nil {
		t.Fatalf("64 bytes refused: %v", err)
	}
}

func TestWorkloadVMDirChecksOnlyWithQEMU(t *testing.T) {
	long := "/" + strings.Repeat("a", 79)
	if _, err := loadVM(t, `{`+vmBase+`,"runtime_cache":"`+long+`/c.json"}`, nil); err != nil {
		t.Fatalf("derived 80-byte default refused without allow_qemu: %v", err)
	}
	if _, err := loadVM(t, `{`+vmBase+`,"workload_areas_dir":"/srv/w","workload_vm_dir":"/srv/w/vm"}`, nil); err != nil {
		t.Fatalf("nested dir refused without allow_qemu: %v", err)
	}
}

func TestWorkloadVMDirOverlap(t *testing.T) {
	for _, vm := range []string{"/srv/w", "/srv/w/vm", "/srv"} {
		_, err := loadVM(t, `{`+vmBase+`,"workload_allow_qemu":true,"workload_areas_dir":"/srv/w","workload_vm_dir":"`+vm+`"}`, nil)
		if err == nil || !strings.Contains(err.Error(), "workload_vm_dir") {
			t.Errorf("vm dir %q: err = %v, want an overlap error naming workload_vm_dir", vm, err)
		}
	}
}

func TestWorkloadVMSizesPositive(t *testing.T) {
	for _, kv := range []string{`"workload_vm_scratch_mb":15`, `"workload_vm_overhead_mb":-1`, `"workload_vm_rootfs_max_mb":63`, `"workload_vm_scratch_mb":0`, `"workload_vm_rootfs_max_mb":0`} {
		_, err := loadVM(t, `{`+vmBase+`,`+kv+`}`, nil)
		if err == nil || !strings.Contains(err.Error(), strings.Split(strings.Trim(kv, `"`), `"`)[0]) {
			t.Errorf("%s: err = %v, want an error naming the key", kv, err)
		}
	}
	for _, kv := range []string{`"workload_vm_scratch_mb":16`, `"workload_vm_overhead_mb":0`, `"workload_vm_rootfs_max_mb":64`} {
		if _, err := loadVM(t, `{`+vmBase+`,`+kv+`}`, nil); err != nil {
			t.Errorf("%s: %v", kv, err)
		}
	}
}

func TestWorkloadVMGuestDirMustBeAbsolute(t *testing.T) {
	_, err := loadVM(t, `{`+vmBase+`,"workload_allow_qemu":true,"workload_vm_dir":"/srv/vm","workload_vm_guest_dir":"guest"}`, nil)
	if err == nil || !strings.Contains(err.Error(), "workload_vm_guest_dir must be an absolute path") {
		t.Fatalf("err = %v, want one naming workload_vm_guest_dir", err)
	}
	if _, err := loadVM(t, `{`+vmBase+`,"workload_vm_guest_dir":"guest"}`, nil); err != nil {
		t.Fatalf("relative guest dir refused without allow_qemu: %v", err)
	}
}

// A workload_vm_dir the agent derived from runtime_cache says so, since the
// operator never set workload_vm_dir; an explicit one does not.
func TestWorkloadVMDirDerivedErrorNamesRuntimeCache(t *testing.T) {
	long := "/" + strings.Repeat("a", 79)
	_, err := loadVM(t, `{`+vmBase+`,"workload_allow_qemu":true,"runtime_cache":"`+long+`/c.json"}`, nil)
	if err == nil || !strings.Contains(err.Error(), "workload_vm_dir (derived from runtime_cache)") {
		t.Fatalf("err = %v, want the derived note", err)
	}
	_, err = loadVM(t, `{`+vmBase+`,"workload_allow_qemu":true,"workload_vm_dir":"`+long+`"}`, nil)
	if err == nil || strings.Contains(err.Error(), "derived") {
		t.Fatalf("err = %v, want the plain error for an explicit dir", err)
	}
}
