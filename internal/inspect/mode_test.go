package inspect

import "testing"

// TestRouteMode_Classification pins the per-file mode router decisions for the
// canonical code / iac / prose / skip cases (REQ-24-1). routeMode is the recall
// scan-scope gate: it routes by extension/path and excludes build artifacts,
// shadow trees, lockfiles, minified assets, binaries, and oversized files.
func TestRouteMode_Classification(t *testing.T) {
	const small = 128

	tests := []struct {
		name string
		rel  string
		size int
		want fileMode
	}{
		// --- core code / iac / prose routing ---
		{"go source", "a/b/main.go", small, modeCode},
		{"java source", "src/Main.java", small, modeCode},
		{"csharp source", "Billing.cs", small, modeCode},
		{"python source", "app/handler.py", small, modeCode},
		{"js source", "web/app.js", small, modeCode},
		{"ts source", "web/app.ts", small, modeCode},
		{"helm values", "values.yaml", small, modeIaC},
		{"yaml deploy", "deploy/prod.yaml", small, modeIaC},
		{"terraform", "infra/main.tf", small, modeIaC},
		{"bicep", "infra/main.bicep", small, modeIaC},
		{"readme prose", "README.md", small, modeProse},
		{"txt prose", "notes.txt", small, modeProse},

		// --- code filenames force code mode regardless of extension ---
		{"go.mod manifest", "go.mod", small, modeCode},
		{"pom.xml manifest", "service/pom.xml", small, modeCode},
		{"package.json manifest", "web/package.json", small, modeCode},
		{"requirements.txt manifest", "py/requirements.txt", small, modeCode},
		{"csproj manifest", "App/App.csproj", small, modeCode},

		// --- scan-scope excludes (skip) ---
		{"dot-git tree", ".git/config", small, modeSkip},
		{"node_modules", "web/node_modules/left-pad/index.js", small, modeSkip},
		{"vendor tree", "vendor/github.com/x/y.go", small, modeSkip},
		{"terraform cache", ".terraform/modules/x.tf", small, modeSkip},
		{"dist artifact", "dist/bundle.js", small, modeSkip},
		{"build artifact", "build/out.go", small, modeSkip},
		{"target artifact", "target/classes/X.java", small, modeSkip},
		{"bin artifact", "bin/tool.go", small, modeSkip},
		{"next shadow tree", ".next/server/page.js", small, modeSkip},
		{"claude worktrees shadow tree", ".claude/worktrees/wt-1/main.go", small, modeSkip},
		{"lockfile", "go.lock", small, modeSkip},
		{"minified js", "web/app.min.js", small, modeSkip},
		{"minified css", "web/app.min.css", small, modeSkip},
		{"png binary", "img/logo.png", small, modeSkip},
		{"class binary", "Main.class", small, modeSkip},
		{"oversized file", "huge.go", maxFileBytes + 1, modeSkip},
		{"unknown extension", "Makefile.unknownext", small, modeSkip},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := routeMode(tt.rel, tt.size)
			if got != tt.want {
				t.Fatalf("routeMode(%q, %d) = %v, want %v", tt.rel, tt.size, got, tt.want)
			}
		})
	}
}

// TestRouteMode_String pins the human-readable mode names (used in any future
// per-mode reporting). String() must be stable.
func TestRouteMode_String(t *testing.T) {
	tests := []struct {
		m    fileMode
		want string
	}{
		{modeSkip, "skipped"},
		{modeIaC, "iac"},
		{modeCode, "code"},
		{modeProse, "prose"},
	}
	for _, tt := range tests {
		if got := tt.m.String(); got != tt.want {
			t.Fatalf("fileMode(%d).String() = %q, want %q", tt.m, got, tt.want)
		}
	}
}
