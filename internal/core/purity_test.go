package core

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// forbiddenImports are the packages that would make the Functional Core
// impure. The handoff requires the routing logic to be pure functions so that
// the Tier 2 proof has a well-defined domain; this test is what makes that a
// build-time fact rather than a convention.
var forbiddenImports = map[string]string{
	"encoding/json": "JSON decoding belongs to the Imperative Shell",
	"context":       "cancellation belongs to the Imperative Shell",
	"net":           "network I/O belongs to the Imperative Shell",
	"net/http":      "network I/O belongs to the Imperative Shell",
	"os":            "process and file I/O belongs to the Imperative Shell",
	"os/exec":       "process spawning belongs to the Imperative Shell",
	"io":            "stream I/O belongs to the Imperative Shell",
	"bufio":         "stream I/O belongs to the Imperative Shell",
	"sync":          "concurrency belongs to the Imperative Shell",
	"sync/atomic":   "concurrency belongs to the Imperative Shell",
	"time":          "clocks and timeouts belong to the Imperative Shell",
	"crypto/rand":   "entropy belongs to the Imperative Shell",
	"math/rand":     "entropy belongs to the Imperative Shell",
	"log":           "logging belongs to the Imperative Shell",
	"slog":          "logging belongs to the Imperative Shell",
	"reflect":       "reflection hides the closed-form domain the proof needs",
	"unsafe":        "unsafe punning would defeat the Z3 domain model",
}

// TestFunctionalCoreImportsNoIO enforces the purity boundary of this package.
//
// It is deliberately a static check on the AST rather than a behavioural test:
// a purity violation is a structural defect, and catching it here means the Z3
// script's domain assumptions cannot silently drift out from under the proof.
func TestFunctionalCoreImportsNoIO(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	var checked int
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		checked++
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import in %s: %v", name, err)
			}
			if reason, bad := forbiddenImports[p]; bad {
				t.Errorf("%s imports %q: %s", name, p, reason)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no non-test Go files found; the purity check would pass vacuously")
	}
	t.Logf("checked %d source files for purity", checked)
}
