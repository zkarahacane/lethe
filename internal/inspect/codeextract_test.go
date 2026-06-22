package inspect

import (
	"testing"

	"github.com/zkarahacane/lethe/internal/engine"
)

// harvestValues runs extractCodeL0 → (shouldDropL0) → decomposePath →
// (shouldDropCand) over a single file and returns the surviving candidate
// values, mirroring exactly what the harvest wiring (Task 3) does. Test-only.
func harvestValues(rel, content string) []harvestCand {
	var out []harvestCand
	for _, l0 := range extractCodeL0(rel, content) {
		if shouldDropL0(l0) {
			continue
		}
		for _, c := range decomposePath(l0.raw, l0.category) {
			if shouldDropCand(c) {
				continue
			}
			out = append(out, c)
		}
	}
	return out
}

func hasValue(cands []harvestCand, want string) bool {
	for _, c := range cands {
		if c.value == want {
			return true
		}
	}
	return false
}

func valueCategory(cands []harvestCand, want string) (engine.Category, bool) {
	for _, c := range cands {
		if c.value == want {
			return c.category, true
		}
	}
	return "", false
}

// TestCodeL0_Imports covers REQ-24-1 acceptance: code-mode files surface org
// segments from imports, package/namespace declarations, and dependency
// manifests via regex (NO AST).
func TestCodeL0_Imports(t *testing.T) {
	t.Run("go import surfaces dotted host head", func(t *testing.T) {
		got := harvestValues("svc/foo.go", `import "git.acme.internal/team/sdk"`)
		if !hasValue(got, "git.acme.internal") {
			t.Fatalf("expected candidate %q from go import, got %+v", "git.acme.internal", got)
		}
		cat, _ := valueCategory(got, "git.acme.internal")
		if cat != engine.CategoryFQDN {
			t.Fatalf("dotted host head %q category = %v, want CategoryFQDN", "git.acme.internal", cat)
		}
	})

	t.Run("csharp namespace surfaces dotted package", func(t *testing.T) {
		got := harvestValues("Billing.cs", "namespace Orgcorp.Billing")
		// The whole dotted namespace is surfaced (decomposition / tokenizer then
		// splits Orgcorp out downstream).
		if !hasValue(got, "Orgcorp.Billing") {
			t.Fatalf("expected candidate %q from C# namespace, got %+v", "Orgcorp.Billing", got)
		}
		cat, _ := valueCategory(got, "Orgcorp.Billing")
		if cat != engine.CategoryTerm {
			t.Fatalf("dotted namespace %q category = %v, want CategoryTerm", "Orgcorp.Billing", cat)
		}
	})

	t.Run("go.mod module and require surface candidates", func(t *testing.T) {
		content := "module git.acme.internal/app\n\nrequire github.com/orgcorp/x v1.2.3\n"
		got := harvestValues("go.mod", content)
		if !hasValue(got, "git.acme.internal/app") {
			// module head is a dotted host with a path; decomposePath surfaces the
			// dotted host head.
			if !hasValue(got, "git.acme.internal") {
				t.Fatalf("expected module candidate (git.acme.internal[/app]) from go.mod, got %+v", got)
			}
		}
		// the require line is a dotted host (github.com/orgcorp/x) — kept even though
		// "github" is a common root, because it is a dotted host with a path.
		if !hasValue(got, "github.com") {
			t.Fatalf("expected require dotted-host candidate %q from go.mod, got %+v", "github.com", got)
		}
	})

	t.Run("relative and local imports are dropped", func(t *testing.T) {
		// Each of these carries no org fingerprint and must yield nothing.
		for _, raw := range []string{"./util", "../models", "@/lib"} {
			got := decomposePath(raw, "import")
			if len(got) != 0 {
				t.Fatalf("relative import %q must yield no candidate, got %+v", raw, got)
			}
		}
	})

	t.Run("stdlib roots dropped but dotted public hosts kept", func(t *testing.T) {
		// bare stdlib import -> nothing
		got := harvestValues("a.go", "import \"fmt\"\nimport \"os\"\n")
		if len(got) != 0 {
			t.Fatalf("stdlib imports must yield no candidate, got %+v", got)
		}
		// github.com/<org>/... -> kept (dotted host, even though "github" is common)
		got2 := harvestValues("b.go", `import "github.com/orgcorp/widget"`)
		if !hasValue(got2, "github.com") {
			t.Fatalf("dotted public host github.com must be kept, got %+v", got2)
		}
	})
}

// TestDecompose covers the dotted/slashed/scoped decomposition rules directly.
func TestDecompose(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		category string
		want     string // a value that must be present
		wantCat  engine.Category
		wantNone bool // if true, expect zero candidates
	}{
		{name: "dotted host import", raw: "git.acme.internal/team/sdk", category: "import", want: "git.acme.internal", wantCat: engine.CategoryFQDN},
		{name: "dotted namespace import", raw: "com.acme.billing", category: "import", want: "com.acme.billing", wantCat: engine.CategoryTerm},
		{name: "csharp dotted namespace package", raw: "Orgcorp.Billing", category: "package", want: "Orgcorp.Billing", wantCat: engine.CategoryTerm},
		{name: "endpoint host", raw: "api.orgcorp.example:8443/health", category: "endpoint", want: "api.orgcorp.example", wantCat: engine.CategoryFQDN},
		{name: "npm scope surfaces org", raw: "@orgcorp/ui", category: "package", want: "orgcorp", wantCat: engine.CategoryTerm},
		{name: "slashed import first segment", raw: "lodashx/merge", category: "import", want: "lodashx", wantCat: engine.CategoryTerm},
		{name: "relative import dropped", raw: "./util", category: "import", wantNone: true},
		{name: "path-alias root dropped", raw: "@/lib", category: "import", wantNone: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decomposePath(tt.raw, tt.category)
			if tt.wantNone {
				if len(got) != 0 {
					t.Fatalf("decomposePath(%q,%q) = %+v, want none", tt.raw, tt.category, got)
				}
				return
			}
			if !hasValue(got, tt.want) {
				t.Fatalf("decomposePath(%q,%q) = %+v, want value %q", tt.raw, tt.category, got, tt.want)
			}
			cat, _ := valueCategory(got, tt.want)
			if cat != tt.wantCat {
				t.Fatalf("decomposePath(%q,%q) value %q category = %v, want %v", tt.raw, tt.category, tt.want, cat, tt.wantCat)
			}
		})
	}
}

// TestCodeL0_NoAST is a structural guard: extractCodeL0 must surface candidates
// from a multi-language mix without any parser. (The no-parser-import invariant
// is enforced at build/vet time + the import-set assertion in the package; this
// test pins the cross-language behavior.)
func TestCodeL0_NoAST(t *testing.T) {
	cases := []struct {
		rel     string
		content string
		want    string
	}{
		{"App.java", "package com.orgcorp.app;\nimport com.orgcorp.util.Thing;", "com.orgcorp.app"},
		{"mod.py", "from orgcorp.client import API", "orgcorp.client"},
		{"web/app.ts", `import { x } from "@orgcorp/sdk"`, "orgcorp"},
		{"App/App.csproj", `<RootNamespace>OrgCorp.App</RootNamespace>`, "OrgCorp.App"},
	}
	for _, c := range cases {
		t.Run(c.rel, func(t *testing.T) {
			got := harvestValues(c.rel, c.content)
			if !hasValue(got, c.want) {
				t.Fatalf("extractCodeL0(%q) did not surface %q; got %+v", c.rel, c.want, got)
			}
		})
	}
}
