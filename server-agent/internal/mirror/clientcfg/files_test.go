// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package clientcfg

import (
	"os"
	"path/filepath"
	"testing"
)

func TestXMLMarkerOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".m2", "settings.xml")
	content := MavenSettings(Profile{Port: 7480, Maven: "central"})
	if st, err := WriteManaged(path, content); err != nil || st != StateWritten {
		t.Fatalf("first write = %v, %v", st, err)
	}
	if st, err := WriteManaged(path, content); err != nil || st != StateUnchanged {
		t.Fatalf("second write = %v, %v", st, err)
	}
	if ok, err := IsManagedFile(path); err != nil || !ok {
		t.Fatalf("IsManagedFile = %v, %v", ok, err)
	}
	if st, err := RemoveManaged(path); err != nil || st != StateRemoved {
		t.Fatalf("remove = %v, %v", st, err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("file still there: %v", err)
	}
}

func TestMavenSettingsUserOwned(t *testing.T) {
	content := MavenSettings(Profile{Port: 7480, Maven: "central"})
	for name, own := range map[string]string{
		"xml declaration":    "<?xml version=\"1.0\"?>\n<settings/>\n",
		"marker no newline":  MarkerXML,
		"marker text behind": MarkerXML + " x\n<settings/>\n",
	} {
		path := filepath.Join(t.TempDir(), "settings.xml")
		if err := os.WriteFile(path, []byte(own), 0o600); err != nil {
			t.Fatal(err)
		}
		if st, err := WriteManaged(path, content); err != nil || st != StateUserOwned {
			t.Errorf("%s: write = %v, %v", name, st, err)
		}
		if st, err := RemoveManaged(path); err != nil || st != StateUserOwned {
			t.Errorf("%s: remove = %v, %v", name, st, err)
		}
		if got := readFile(t, path); got != own {
			t.Errorf("%s: file changed: %q", name, got)
		}
	}
}
