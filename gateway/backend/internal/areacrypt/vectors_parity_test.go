// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areacrypt

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The ServerAgent module carries its own copy of this package (it cannot
// import the gateway's). These tests keep the copy from drifting: the same
// vectors file, byte for byte, and the same exported API.

const agentAreacrypt = "../../../../server-agent/internal/areacrypt"

func TestAgentVectorsAreIdentical(t *testing.T) {
	own, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := os.ReadFile(filepath.Join(agentAreacrypt, "testdata", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(own, agent) {
		t.Fatal("server-agent/internal/areacrypt/testdata/vectors.json differs from this package's vectors.json; the two copies must stay byte-identical")
	}
}

func TestAgentExportedAPIIsIdentical(t *testing.T) {
	own, agent := exportedIdentifiers(t, "."), exportedIdentifiers(t, agentAreacrypt)
	if len(own) == 0 {
		t.Fatal("no exported identifiers found")
	}
	if !slices.Equal(own, agent) {
		t.Fatalf("exported API of the server-agent copy differs:\n gateway: %v\n agent:   %v", own, agent)
	}
}

// exportedIdentifiers returns, sorted, the exported top-level names of the
// non-test files of dir, and the exported methods as "Recv.Name".
func exportedIdentifiers(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var out []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				name := d.Name.Name
				if d.Recv != nil && len(d.Recv.List) == 1 {
					name = receiverName(d.Recv.List[0].Type) + "." + name
				}
				out = append(out, name)
			case *ast.GenDecl:
				out = append(out, genDeclNames(d)...)
			}
		}
	}
	slices.Sort(out)
	return out
}

func receiverName(e ast.Expr) string {
	if s, ok := e.(*ast.StarExpr); ok {
		e = s.X
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return "?"
}

func genDeclNames(d *ast.GenDecl) []string {
	var out []string
	for _, s := range d.Specs {
		switch s := s.(type) {
		case *ast.TypeSpec:
			if s.Name.IsExported() {
				out = append(out, s.Name.Name)
			}
		case *ast.ValueSpec:
			for _, n := range s.Names {
				if n.IsExported() {
					out = append(out, n.Name)
				}
			}
		}
	}
	return out
}
