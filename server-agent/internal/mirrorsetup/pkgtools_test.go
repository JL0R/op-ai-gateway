// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"slices"
	"strings"
	"testing"
)

// wantPkgProfile is the profile the generators get for the package flags of
// TestCondaNPMMavenFilesWritten.
var wantPkgProfile = clientcfg.Profile{
	Host: "127.0.0.1", Port: 7480,
	Conda: []clientcfg.CondaChannel{{Source: "cf", Channel: "conda-forge"}},
	NPM:   "npmjs", Maven: "maven-central",
}

var pkgArgs = []string{"--system-tools", "--no-pypi", "--conda", "cf=conda-forge", "--npm", "npmjs", "--maven", "maven-central"}

const mavenMissingMsg = "mirror-setup: maven: no /etc/maven (no distribution Maven); settings.xml not written"

func mkdirMaven(t *testing.T, o Options) {
	t.Helper()
	if err := os.MkdirAll(rooted(o, "/etc/maven"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// stateFiles are the paths of the state's files entries.
func stateFiles(st map[string]any) []string {
	var out []string
	files, _ := st["files"].([]any)
	for _, f := range files {
		if m, ok := f.(map[string]any); ok {
			p, _ := m["path"].(string)
			out = append(out, p)
		}
	}
	return out
}

// TestCondaNPMMavenFilesWritten: with /etc/maven the three system files
// hold the generators' contents, and the state (version 4) records the
// flags, the files and the created /etc/conda.
func TestCondaNPMMavenFilesWritten(t *testing.T) {
	o := testOptions(t)
	mkdirMaven(t, o)
	mustRun(t, o, pkgArgs...)

	for p, want := range map[string][]byte{
		condarcPath:       clientcfg.Condarc(wantPkgProfile),
		npmrcPath:         clientcfg.Npmrc(wantPkgProfile),
		mavenSettingsPath: clientcfg.MavenSettings(wantPkgProfile),
	} {
		if got := readFile(t, rooted(o, p)); len(want) == 0 || !bytes.Equal(got, want) {
			t.Errorf("%s =\n%s\nwant\n%s", p, got, want)
		}
	}
	if got, want := string(readFile(t, rooted(o, npmrcPath))), clientcfg.Marker+"\nregistry=http://127.0.0.1:7480/npmjs/\n"; got != want {
		t.Errorf("npmrc = %q, want %q", got, want)
	}

	raw := readFile(t, rooted(o, statePath))
	want := `{"version":4,"port":7480,"system_tools":true,"containers":false,"pypi":"","pypi_extra":[],` +
		`"files":[{"path":"/etc/conda/.condarc"},{"path":"/etc/npmrc"},{"path":"/etc/maven/settings.xml"}],` +
		`"created_dirs":["/etc/conda"],"conda":[{"name":"cf","channel":"conda-forge"}],"npm":"npmjs","maven":"maven-central",` +
		`"at":"2026-12-10T09:30:00Z"}`
	if strings.TrimSpace(string(raw)) != want {
		t.Fatalf("state.json =\n%s\nwant\n%s", raw, want)
	}
}

// TestPackageFilesAfterPyPIAndEnvironment: the package files come after
// pip.conf, uv.toml and the /etc/environment block, in the order .condarc,
// npmrc, settings.xml.
func TestPackageFilesAfterPyPIAndEnvironment(t *testing.T) {
	o := testOptions(t)
	mkdirMaven(t, o)
	out := mustRun(t, o, "--system-tools", "--hf", "hf", "--conda", "cf=conda-forge", "--npm", "npmjs", "--maven", "maven-central")
	order := []string{"wrote /etc/pip.conf", "wrote /etc/uv/uv.toml", "/etc/environment", "wrote /etc/conda/.condarc", "wrote /etc/npmrc", "wrote /etc/maven/settings.xml"}
	last := -1
	for _, line := range order {
		i := strings.Index(out, line)
		if i < 0 || i < last {
			t.Fatalf("output %q: %q missing or out of order (want %v)", out, line, order)
		}
		last = i
	}
	want := []string{pipConfPath, uvTomlPath, condarcPath, npmrcPath, mavenSettingsPath}
	if got := stateFiles(readState(t, o)); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
}

// TestOperatorFilesBackedUpAndRestored: an operator's /etc/npmrc and
// /etc/maven/settings.xml are moved to the backup directory and put back
// byte for byte by --remove (after a rerun, which backs them up again under
// the same names); the created /etc/conda goes when empty, and the state
// with it.
func TestOperatorFilesBackedUpAndRestored(t *testing.T) {
	o := testOptions(t)
	npmrc := []byte("registry=https://npm.example.test/\n")
	settings := []byte("<settings><localRepository>/srv/m2</localRepository></settings>\n")
	writeFile(t, rooted(o, npmrcPath), npmrc, 0o644)
	writeFile(t, rooted(o, mavenSettingsPath), settings, 0o644)
	before := treeSnapshot(t, o.Root)

	out := mustRun(t, o, pkgArgs...)
	for p, bk := range map[string]string{npmrcPath: backupDir + "/npmrc", mavenSettingsPath: backupDir + "/settings.xml"} {
		if !strings.Contains(out, "moved "+p+" to "+bk) {
			t.Errorf("output %q: no move of %s to %s", out, p, bk)
		}
	}
	if got := readFile(t, rooted(o, backupDir+"/npmrc")); !bytes.Equal(got, npmrc) {
		t.Errorf("npmrc backup = %q", got)
	}
	if got := readFile(t, rooted(o, backupDir+"/settings.xml")); !bytes.Equal(got, settings) {
		t.Errorf("settings.xml backup = %q", got)
	}
	st := readState(t, o)
	files, _ := st["files"].([]any)
	backups := map[string]string{}
	for _, f := range files {
		m, _ := f.(map[string]any)
		p, _ := m["path"].(string)
		bk, _ := m["backup"].(string)
		backups[p] = bk
	}
	if backups[npmrcPath] != backupDir+"/npmrc" || backups[mavenSettingsPath] != backupDir+"/settings.xml" || backups[condarcPath] != "" {
		t.Fatalf("files = %v, want the npmrc and settings.xml backups", files)
	}

	// A rerun restores first and backs up again: the same backup names, no
	// numbered second copy.
	mustRun(t, o, pkgArgs...)
	absent(t, rooted(o, backupDir+"/npmrc.1"))
	absent(t, rooted(o, backupDir+"/settings.xml.1"))
	if got := readFile(t, rooted(o, backupDir+"/npmrc")); !bytes.Equal(got, npmrc) {
		t.Errorf("npmrc backup after the rerun = %q", got)
	}

	out = mustRun(t, o, "--remove")
	if !strings.Contains(out, "removed /etc/conda\n") {
		t.Errorf("output %q: /etc/conda not removed", out)
	}
	sameTree(t, o.Root, before)
}

// TestMavenSkippedWithoutEtcMaven: without /etc/maven (or with a link
// there) settings.xml is not written and the run says so; maven is still
// recorded.
func TestMavenSkippedWithoutEtcMaven(t *testing.T) {
	for _, link := range []bool{false, true} {
		o := testOptions(t)
		if link {
			target := rooted(o, "/opt/maven-conf")
			for _, d := range []string{target, rooted(o, "/etc")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, rooted(o, "/etc/maven")); err != nil {
				if isWindows() {
					t.Skipf("no symlinks: %v", err)
				}
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		if err := Run(o, pkgArgs, &out); err != nil {
			t.Fatalf("link %v: Run: %v (exit 0 wanted)", link, err)
		}
		if !strings.Contains(out.String(), mavenMissingMsg+"\n") {
			t.Errorf("link %v: output %q lacks %q", link, out.String(), mavenMissingMsg)
		}
		st := readState(t, o)
		if st["maven"] != "maven-central" || st["incomplete"] != nil {
			t.Errorf("link %v: state = %v, want maven recorded, complete", link, st)
		}
		if got := stateFiles(st); slices.Contains(got, mavenSettingsPath) {
			t.Errorf("link %v: files = %v, want no settings.xml", link, got)
		}
		absent(t, rooted(o, mavenSettingsPath))
		if link {
			absent(t, rooted(o, "/opt/maven-conf/settings.xml"))
		}
	}
}

// TestPackageFlagsRecordedWithoutSystemTools: --npm alone writes no file
// but records the source.
func TestPackageFlagsRecordedWithoutSystemTools(t *testing.T) {
	o := testOptions(t)
	mkdirMaven(t, o)
	mustRun(t, o, "--npm", "npmjs")
	st := readState(t, o)
	if st["npm"] != "npmjs" || st["system_tools"] != false || st["version"] != float64(4) {
		t.Fatalf("state = %v, want npm recorded, system_tools false, version 4", st)
	}
	if got := stateFiles(st); len(got) != 0 {
		t.Fatalf("files = %v, want none", got)
	}
	absent(t, rooted(o, npmrcPath))
	absent(t, rooted(o, "/etc/conda"))
}

// TestPackageFlagValidation: malformed, invalid, repeated or too many
// --conda entries and an invalid --npm or --maven name are usage errors
// that change nothing.
func TestPackageFlagValidation(t *testing.T) {
	var many []string
	for i := range 17 {
		many = append(many, fmt.Sprintf("s%d=c%d", i, i))
	}
	cases := [][]string{
		{"--conda", "cf"},
		{"--conda", "cf=Bad"},
		{"--conda", "Bad=conda-forge"},
		{"--conda", "v1=conda-forge"},
		{"--conda", "cf="},
		{"--conda", "a=x,a=y"},
		{"--conda", "a=x", "--conda", "a=y"},
		{"--conda", "a=x,b=x"},
		{"--conda", strings.Join(many, ",")},
		{"--npm", "v1"},
		{"--npm", "Bad"},
		{"--maven", "files"},
		{"--maven", "a b"},
	}
	for _, args := range cases {
		o := testOptions(t)
		err := Run(o, append([]string{"--system-tools"}, args...), io.Discard)
		if err == nil || exitCode(t, err) != 2 {
			t.Fatalf("%v: err = %v, want a usage error (exit 2)", args, err)
		}
		absent(t, rooted(o, statePath))
		absent(t, rooted(o, pipConfPath))
	}
	o := testOptions(t)
	mustRun(t, o, "--conda", strings.Join(many[:16], ","))
	if conda, _ := readState(t, o)["conda"].([]any); len(conda) != 16 {
		t.Fatalf("conda = %v, want 16 entries", conda)
	}
}

// TestPackageFlagsRefusedWithRemove: --remove takes none of them.
func TestPackageFlagsRefusedWithRemove(t *testing.T) {
	for _, args := range [][]string{{"--conda", "cf=conda-forge"}, {"--npm", "npmjs"}, {"--maven", "maven-central"}} {
		o := testOptions(t)
		if err := Run(o, append([]string{"--remove"}, args...), io.Discard); err == nil || exitCode(t, err) != 2 {
			t.Fatalf("--remove %v: err = %v, want a usage error", args, err)
		}
	}
}

// TestCondaRecordedInProfileChannelOrder: the conda list a setup records is
// exactly the profile's CondaChannels() order, which the agent's setup
// status compares element by element. A profile with a repeated source and
// a repeated channel is deduplicated by CondaChannels; the command line
// made from that list records it unchanged.
func TestCondaRecordedInProfileChannelOrder(t *testing.T) {
	profile := clientcfg.Profile{Port: 7480, Conda: []clientcfg.CondaChannel{
		{Source: "cf", Channel: "conda-forge"},
		{Source: "cf", Channel: "bioconda"},    // repeated source
		{Source: "bio", Channel: "bioconda"},   // first bioconda
		{Source: "nv", Channel: "conda-forge"}, // repeated channel
		{Source: "nv", Channel: "nvidia"},
	}}
	ch := profile.CondaChannels()
	var items []string
	var want []condaChannel
	for _, c := range ch {
		items = append(items, c.Source+"="+c.Channel)
		want = append(want, condaChannel{Name: c.Source, Channel: c.Channel})
	}
	if len(want) != 3 {
		t.Fatalf("CondaChannels = %v, want cf/conda-forge, bio/bioconda, nv/nvidia", ch)
	}
	o := testOptions(t)
	mustRun(t, o, "--system-tools", "--no-pypi", "--conda", strings.Join(items, ","))
	var st struct {
		Conda []condaChannel `json:"conda"`
	}
	if err := json.Unmarshal(readFile(t, rooted(o, statePath)), &st); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Conda, want) {
		t.Fatalf("recorded conda = %v, want %v", st.Conda, want)
	}
	if got, w := readFile(t, rooted(o, condarcPath)), clientcfg.Condarc(profile); !bytes.Equal(got, w) {
		t.Fatalf(".condarc =\n%s\nwant\n%s", got, w)
	}
}

// TestStateV4ReadAndOlderStillRead: a version 4 state with the package
// files restores them; a version 3 state with apt, oci and Docker records
// and minimal version 2 and 3 states still restore.
func TestStateV4ReadAndOlderStillRead(t *testing.T) {
	o := testOptions(t)
	mkdirMaven(t, o)
	npmrc := []byte("registry=https://npm.example.test/\n")
	writeFile(t, rooted(o, npmrcPath), npmrc, 0o644)
	mustRun(t, o, pkgArgs...)
	if v := readState(t, o)["version"]; v != float64(4) {
		t.Fatalf("version = %v, want 4", v)
	}
	mustRun(t, o, "--remove")
	absent(t, rooted(o, statePath))
	absent(t, rooted(o, condarcPath))
	absent(t, rooted(o, mavenSettingsPath))
	if got := readFile(t, rooted(o, npmrcPath)); !bytes.Equal(got, npmrc) {
		t.Fatalf("npmrc = %q, want the operator's", got)
	}

	// A version 3 state with apt, oci and Docker records (and the
	// /etc/environment block) restores the host exactly.
	o = testOptions(t)
	writeFile(t, rooted(o, ubuntuSourcesPath), []byte(ubuntuSources), 0o644)
	writeFile(t, rooted(o, environmentPath), []byte("PATH=\"/usr/bin:/bin\"\n"), 0o644)
	writeFile(t, rooted(o, daemonJSONPath), []byte(daemonWithMirror), 0o644)
	before := treeSnapshot(t, o.Root)
	mustRun(t, o, fullSetupArgs...)
	if st := readState(t, o); st["version"] != float64(3) || st["docker_file"] == nil || st["oci"] == nil || st["apt"] == nil {
		t.Fatalf("state = %v, want a version 3 state with apt, oci and docker_file", st)
	}
	mustRun(t, o, "--remove")
	sameTree(t, o.Root, before)

	for _, v := range []int{2, 3} {
		o := testOptions(t)
		pip := append([]byte(clientcfg.Marker+"\n"), []byte("[global]\n")...)
		writeFile(t, rooted(o, pipConfPath), pip, 0o644)
		raw, _ := json.Marshal(map[string]any{
			"version": v, "port": 7480, "files": []any{map[string]any{"path": pipConfPath}},
			"environment": map[string]any{"backup": backupDir + "/environment"},
		})
		writeFile(t, rooted(o, statePath), raw, 0o644)
		mustRun(t, o, "--remove")
		absent(t, rooted(o, pipConfPath))
		absent(t, rooted(o, statePath))
	}
}

// TestReadStateRefusesForeignPackageFile: a files entry naming another
// path below /etc/maven or /etc/conda is refused, nothing touched.
func TestReadStateRefusesForeignPackageFile(t *testing.T) {
	for _, p := range []string{"/etc/maven/m2.conf", "/etc/conda/condarc", "/etc/npmrc.d/x"} {
		o := testOptions(t)
		victim := []byte("keep\n")
		writeFile(t, rooted(o, p), victim, 0o644)
		raw, _ := json.Marshal(map[string]any{"version": 4, "port": 7480, "files": []any{map[string]any{"path": p}}})
		writeFile(t, rooted(o, statePath), raw, 0o644)
		if err := Run(o, []string{"--remove"}, io.Discard); err == nil || !strings.Contains(err.Error(), "does not manage") {
			t.Fatalf("%s: err = %v, want a refusal", p, err)
		}
		if got := readFile(t, rooted(o, p)); !bytes.Equal(got, victim) {
			t.Fatalf("%s changed", p)
		}
	}
}

// TestUsageNamesPackageFlags: -h lists the three flags and their files.
func TestUsageNamesPackageFlags(t *testing.T) {
	out := mustRun(t, testOptions(t), "-h")
	for _, s := range []string{"--conda NAME=CHANNEL", "--npm NAME", "--maven NAME", condarcPath, npmrcPath, mavenSettingsPath} {
		if !strings.Contains(out, s) {
			t.Errorf("usage lacks %q", s)
		}
	}
}

// TestBackupKeptWhenItsDirectoryIsGone: an operator's file backed up from a
// directory a purged package then took with it (apt purge maven removes
// /etc/maven) is not put back and its directory is not recreated: the
// backup stays in the backup directory, the run says where, and --remove,
// a fresh setup and a direct rerun all complete. The same holds for
// /etc/uv, and for a directory replaced by a file.
func TestBackupKeptWhenItsDirectoryIsGone(t *testing.T) {
	operator := []byte("<settings><localRepository>/srv/m2</localRepository></settings>\n")
	uvToml := []byte("index-url = \"https://pypi.example.test/simple/\"\n")
	for _, tc := range []struct {
		name, file, dir, bk string
		content             []byte
		args                []string
		asFile, rerun       bool
	}{
		{"maven", mavenSettingsPath, "/etc/maven", backupDir + "/settings.xml", operator, pkgArgs, false, false},
		{"maven rerun", mavenSettingsPath, "/etc/maven", backupDir + "/settings.xml", operator, pkgArgs, false, true},
		{"maven now a file", mavenSettingsPath, "/etc/maven", backupDir + "/settings.xml", operator, pkgArgs, true, false},
		{"uv", uvTomlPath, "/etc/uv", backupDir + "/uv.toml", uvToml, []string{"--system-tools"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := testOptions(t)
			writeFile(t, rooted(o, tc.file), tc.content, 0o644)
			mustRun(t, o, tc.args...)
			if got := readFile(t, rooted(o, tc.bk)); !bytes.Equal(got, tc.content) {
				t.Fatalf("backup = %q", got)
			}
			if err := os.RemoveAll(rooted(o, tc.dir)); err != nil {
				t.Fatal(err)
			}
			if tc.asFile {
				writeFile(t, rooted(o, tc.dir), []byte("not a directory\n"), 0o644)
			}
			kept := "kept the earlier " + tc.file + " at " + tc.bk + " (" + tc.dir + " is gone)\n"

			first := "--remove"
			if tc.rerun {
				first = ""
			}
			var out bytes.Buffer
			args := tc.args
			if first != "" {
				args = []string{first}
			}
			if err := Run(o, args, &out); err != nil {
				t.Fatalf("Run(%q) after %s went: %v", args, tc.dir, err)
			}
			if !strings.Contains(out.String(), kept) {
				t.Errorf("output %q lacks %q", out.String(), kept)
			}
			if got := readFile(t, rooted(o, tc.bk)); !bytes.Equal(got, tc.content) {
				t.Errorf("backup after the run = %q, want the operator's file", got)
			}
			if tc.asFile {
				if got := string(readFile(t, rooted(o, tc.dir))); got != "not a directory\n" {
					t.Errorf("%s = %q, want the file left alone", tc.dir, got)
				}
			} else if tc.dir == "/etc/maven" {
				absent(t, rooted(o, tc.dir))
			}
			if !tc.rerun {
				absent(t, rooted(o, statePath))
				// The kept backup survives the cleanup of --remove, and a
				// fresh setup neither needs nor touches it.
				mustRun(t, o, tc.args...)
				mustRun(t, o, "--remove")
				if got := readFile(t, rooted(o, tc.bk)); !bytes.Equal(got, tc.content) {
					t.Errorf("backup after a fresh setup and --remove = %q", got)
				}
			}
			if st, err := os.ReadFile(rooted(o, statePath)); err == nil && strings.Contains(string(st), tc.bk+`"`) {
				t.Errorf("state still names the kept backup: %s", st)
			}
		})
	}
}
