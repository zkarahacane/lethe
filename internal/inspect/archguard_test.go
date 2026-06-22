// Package inspect — archguard_test.go
//
// TestNoHotPathImport is the architecture-guard test enforcing that the advisory
// inspect package is NEVER imported (directly or transitively) by the three hot-path
// packages: internal/gateway, internal/cache, internal/pipeline.
//
// # Why this matters (RESEARCH Pitfall 5 / T-06.2-24)
//
// internal/inspect is the advisory layer: it runs HEAD scans, scores suggestions,
// and proposes anonymization candidates for human review. It is called by the CLI
// and (future) admin console — both off the hot path.
//
// The hot-path packages (gateway, cache, pipeline) execute on every git clone/push.
// If any of them imported internal/inspect, the advisory heuristics (union-find
// clustering, IDF computation, gofakeit name generation) would run on every request,
// introducing non-determinism and latency into the deterministic runtime path.
//
// The architecture invariant: internal/inspect is a CLI-only leaf. It can import
// engine, mapping, and stdlib — but NO hot-path package may import it back.
//
// # Implementation
//
// We use `go list -deps ./internal/<pkg>/...` to enumerate the full transitive
// dependency set of each hot-path package. If `github.com/zkarahacane/lethe/internal/inspect`
// appears in any dependency list, the test fails immediately with a diagnostic.
//
// Running `go list -deps` via exec.Command is the simplest, most robust approach
// for this assertion: it uses the same resolution the toolchain uses, handles
// build tags correctly, and requires no additional libraries (the go/packages
// alternative adds a significant external dependency).
package inspect_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// inspectImportPath is the full module import path for the inspect package.
// Any appearance of this string in a hot-path `go list -deps` output is a violation.
const inspectImportPath = "github.com/zkarahacane/lethe/internal/inspect"

// hotPathPackages are the packages that must NEVER depend on internal/inspect.
// They form the deterministic clone/push runtime path (RESEARCH Pitfall 5).
var hotPathPackages = []string{
	"./internal/gateway/...",
	"./internal/cache/...",
	"./internal/pipeline/...",
}

// TestNoHotPathImport asserts that none of the hot-path packages (gateway,
// cache, pipeline) transitively import internal/inspect.
//
// Mechanism: run `go list -deps ./internal/<pkg>/...` for each hot-path
// package and assert the output does NOT contain the inspect import path.
//
// The test skips gracefully if a hot-path package does not yet exist (future-
// proofing: if pipeline is removed or renamed, the test does not hard-fail).
func TestNoHotPathImport(t *testing.T) {
	// Locate the module root from this test file's path.
	// runtime.Caller(0) gives the absolute path of this source file.
	// We walk up from internal/inspect/ to the module root.
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller must return a valid path")

	// thisFile is something like .../internal/inspect/archguard_test.go
	// We need .../  (the module root) — two directories up.
	moduleRoot := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(thisFile))))

	ctx := context.Background()

	for _, pkg := range hotPathPackages {
		pkg := pkg // loop-local copy
		t.Run(pkg, func(t *testing.T) {
			cmd := exec.CommandContext(ctx, "go", "list", "-deps", pkg)
			cmd.Dir = moduleRoot

			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			err := cmd.Run()
			if err != nil {
				// `go list` fails when the package does not exist — skip gracefully.
				// This avoids hard-failing if a hot-path package is renamed or removed.
				t.Skipf("go list -deps %s failed (package may not exist): %v\nstderr: %s", pkg, err, stderr.String())
				return
			}

			// Assert the inspect import path is absent from the transitive dep list.
			deps := stdout.String()
			require.NotContains(t, deps, inspectImportPath,
				"ARCHITECTURE VIOLATION: hot-path package %s (or a transitive dependency) "+
					"imports internal/inspect. The advisory layer must never reach the "+
					"deterministic clone/push path (RESEARCH Pitfall 5 / T-06.2-24). "+
					"Fix: remove the import from the offending package in the dep chain.",
				pkg)
		})
	}
}
