// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package filesrc

import (
	"encoding/base64"
	"errors"
	"testing"
)

func TestFromDataURLAnyType(t *testing.T) {
	pdf := []byte("%PDF-1.7 body")
	enc := base64.StdEncoding.EncodeToString(pdf)

	f, err := FromDataURL("data:application/pdf;base64,"+enc, int64(len(pdf)))
	if err != nil || string(f.Data) != string(pdf) || f.MimeType != "application/pdf" || f.Name != "file.pdf" {
		t.Fatalf("pdf = %+v, %v; want the bytes as file.pdf", f, err)
	}
	// The type is normalised like a kept tool file's; parameters go, case folds.
	f, err = FromDataURL("DATA:Text/CSV;charset=utf-8;BASE64,"+base64.StdEncoding.EncodeToString([]byte("a,b")), 10)
	if err != nil || f.MimeType != "text/csv" || string(f.Data) != "a,b" {
		t.Fatalf("csv = %+v, %v; want text/csv", f, err)
	}
	// Unpadded base64 is accepted, a missing type is octet-stream.
	f, err = FromDataURL("data:;base64,"+base64.RawStdEncoding.EncodeToString([]byte("xy")), 10)
	if err != nil || f.MimeType != "application/octet-stream" || string(f.Data) != "xy" {
		t.Fatalf("untyped = %+v, %v", f, err)
	}

	for name, ref := range map[string]string{
		"missing ;base64": "data:application/pdf," + enc,
		"no comma":        "data:application/pdf;base64",
		"not base64":      "data:application/pdf;base64,***",
		"not a data url":  "https://example.test/a.pdf",
	} {
		if _, err := FromDataURL(ref, 1<<20); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := FromDataURL("data:application/pdf;base64,"+enc, int64(len(pdf))-1); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over limit = %v, want ErrTooLarge", err)
	}
	// A payload far above the limit is refused before it is decoded.
	huge := "data:application/pdf;base64," + base64.StdEncoding.EncodeToString(make([]byte, 4096))
	if _, err := FromDataURL(huge, 16); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("huge = %v, want ErrTooLarge", err)
	}
}

func TestRefKinds(t *testing.T) {
	for ref, want := range map[string][2]bool{
		"blob_0123":         {true, false},
		"/me/a.bin":         {false, true},
		"img_0123":          {false, false},
		"data:;base64,AA==": {false, false},
		"me/a.bin":          {false, false},
		"":                  {false, false},
	} {
		if got := [2]bool{IsChatRef(ref), IsAreaPath(ref)}; got != want {
			t.Errorf("%q: chat ref, area path = %v, want %v", ref, got, want)
		}
	}
}
