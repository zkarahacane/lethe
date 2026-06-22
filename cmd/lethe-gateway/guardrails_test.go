// guardrails_test.go — Phase 06.1 Plan 06.1-06. In-package (main) testify
// tests proving the three D-07/SC-4 custom-term guardrail dispositions:
//
//   - TestGuardrail_PathSegment_Refuses (F3): a term that is also a directory /
//     quoted-import segment is dropped from kept and recorded as a
//     "path-segment" refusal.
//   - TestGuardrail_ExampleCoupling (F4): a term equal to a `func Example<Type>()`
//     identifier is kept AND its glued Example* function name(s) are auto-added.
//   - TestGuardrail_ExternalSymbol_Refuses (F5): a term used as `alias.Term`
//     where alias resolves to an external module is dropped and recorded as an
//     "external-selector" refusal; a repo-local selector survives.
//
// Each test builds a real bare repo (init work tree → write files → commit →
// clone --bare) so scanCustomTermGuardrails exercises its actual `git ls-tree`
// / `git show` read path. The git plumbing mirrors the gateway test harness's
// runGit / deterministic-env style (internal/gateway/testhelpers_push_test.go).
package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// guardrailGitEnv returns a deterministic git environment (fixed identity +
// commit dates) so the fixture commits are reproducible and never block on an
// interactive identity prompt. Mirrors gateway integration_test.go gitEnv().
func guardrailGitEnv() []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@test.com",
		"GIT_AUTHOR_DATE=2024-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2024-01-01T00:00:00Z",
	)
}

// runGuardrailGit runs git with args in dir (when non-empty) under the
// deterministic env and fails the test with the combined output on error.
func runGuardrailGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = guardrailGitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed:\n%s", args, out)
}

// buildBareFixture materialises a bare repo from files (relative path → content)
// and returns its path. It writes the files into a work tree, commits them in a
// single commit on branch main, then `git clone --bare` into a sibling dir —
// yielding exactly the bare-repo shape scanCustomTermGuardrails walks.
func buildBareFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := t.TempDir()
	work := filepath.Join(root, "work")
	require.NoError(t, os.MkdirAll(work, 0o755))

	runGuardrailGit(t, work, "init", "-q", "-b", "main", work)

	for rel, content := range files {
		dst := filepath.Join(work, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
		require.NoError(t, os.WriteFile(dst, []byte(content), 0o600))
	}

	runGuardrailGit(t, work, "add", "-A")
	runGuardrailGit(t, work, "commit", "-q", "-m", "fixture")

	bare := filepath.Join(root, "repo.git")
	runGuardrailGit(t, "", "clone", "-q", "--bare", work, bare)
	return bare
}

// discardLogger writes guardrail refusal logs to io.Discard so the tests stay
// quiet while still exercising the logging branch.
func discardLogger() *log.Logger {
	return log.New(os.NewFile(0, os.DevNull), "", 0)
}

// containsRefusal reports whether refusals carries one for term with reason.
func containsRefusal(refusals []termRefusal, term, reason string) bool {
	for _, r := range refusals {
		if r.Term == term && r.Reason == reason {
			return true
		}
	}
	return false
}

// TestLsTree_NonASCIIPath exercises CR-05: a repo containing a file whose name
// has non-ASCII bytes (here a UTF-8 `é`) must be enumerated with the path
// returned RAW, not git-C-quoted. Against the old `git ls-tree -r --name-only`
// + `\n`-split implementation the path comes back as the literal
// `"w\303\251ird file.go"` (surrounding quotes + octal escapes); the `-z`
// NUL-delimited read returns it unquoted so the subsequent `git show` resolves.
func TestLsTree_NonASCIIPath(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("ls-tree fixture test needs a Unix git; GOOS=%s", runtime.GOOS)
	}

	const weird = "wéird file.go" // non-ASCII byte (é) + space → git C-quotes without -z
	bare := buildBareFixture(t, map[string]string{
		"go.mod": "module github.com/acme/widget\n\ngo 1.24\n",
		weird:    "package widget\n",
	})

	ctx := context.Background()
	ref, err := defaultRef(ctx, bare)
	require.NoError(t, err)

	paths, err := lsTree(ctx, bare, ref)
	require.NoError(t, err, "lsTree must not error on a non-ASCII filename")

	// The raw (unquoted) path must be present verbatim — no surrounding
	// double-quotes, no octal escapes.
	assert.Contains(t, paths, weird,
		"lsTree must return the non-ASCII path RAW (got %q)", paths)
	for _, p := range paths {
		assert.NotContains(t, p, `\303`,
			"path %q is C-quoted — the -z NUL read should prevent quoting", p)
		assert.False(t, len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"',
			"path %q is wrapped in C-quote double-quotes — -z should prevent this", p)
	}

	// The raw path must resolve through `git show` (this is the call that
	// aborted the whole scan in CR-05 when the path was quoted).
	content, err := showBlob(ctx, bare, ref, weird)
	require.NoError(t, err, "showBlob must resolve the raw non-ASCII path")
	assert.Contains(t, content, "package widget")
}

// TestGuardrail_NonASCIIPath_ScanCompletes proves the FULL pre-flight scan
// (CR-05) survives a repo whose tree contains a non-ASCII / special filename:
// the scan returns without error and still applies its F3 refusal to a
// colliding term. A C-quoting bug here would abort the scan via showBlob's
// error return and silently disable the guardrail.
func TestGuardrail_NonASCIIPath_ScanCompletes(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("guardrail fixture tests need a Unix git; GOOS=%s", runtime.GOOS)
	}

	// A non-ASCII filename sits alongside a `prometheus/` directory. The scan
	// must enumerate the unicode path without aborting AND still refuse the
	// path-colliding term `prometheus`.
	bare := buildBareFixture(t, map[string]string{
		"go.mod":                  "module github.com/acme/widget\n\ngo 1.24\n",
		"prometheus/collector.go": "package prometheus\n\nfunc Collect() {}\n",
		"café-menu.go":            "package widget\n",
		"main.go":                 "package main\n",
	})

	kept, refusals, err := scanCustomTermGuardrails(
		context.Background(), discardLogger(), bare,
		[]string{"prometheus"}, "github.com/acme/widget",
	)
	require.NoError(t, err, "scan must complete despite a non-ASCII filename (CR-05)")

	assert.NotContains(t, kept, "prometheus",
		"F3 must still refuse a path-segment term when the tree has a non-ASCII path")
	assert.True(t, containsRefusal(refusals, "prometheus", "path-segment"),
		"expected a path-segment refusal, got %+v", refusals)
}

func TestGuardrail_PathSegment_Refuses(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("guardrail fixture tests need a Unix git; GOOS=%s", runtime.GOOS)
	}

	// A `prometheus/` directory AND a quoted import ending `/prometheus` — both
	// F3 signals present so the term `prometheus` cannot be content-masked
	// without desyncing the path.
	bare := buildBareFixture(t, map[string]string{
		"go.mod":                  "module github.com/acme/widget\n\ngo 1.24\n",
		"prometheus/collector.go": "package prometheus\n\nfunc Collect() {}\n",
		"main.go": `package main

import (
	"fmt"

	"github.com/acme/widget/prometheus"
)

func main() { fmt.Println(prometheus.Collect) }
`,
	})

	kept, refusals, err := scanCustomTermGuardrails(
		context.Background(), discardLogger(), bare,
		[]string{"prometheus"}, "github.com/acme/widget",
	)
	require.NoError(t, err)

	assert.NotContains(t, kept, "prometheus", "F3: a path/package-segment term must be refused, not kept")
	assert.True(t, containsRefusal(refusals, "prometheus", "path-segment"),
		"F3: expected a path-segment refusal for %q, got %+v", "prometheus", refusals)
}

func TestGuardrail_ExampleCoupling(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("guardrail fixture tests need a Unix git; GOOS=%s", runtime.GOOS)
	}

	// Two Example couplings: a plain ExampleCollector and a suffixed
	// ExampleRegistry_grouping. Terms Collector and Registry must be KEPT and
	// their glued Example* names auto-added so go test still compiles.
	bare := buildBareFixture(t, map[string]string{
		"go.mod":     "module github.com/acme/widget\n\ngo 1.24\n",
		"metrics.go": "package metrics\n\ntype Collector struct{}\ntype Registry struct{}\n",
		"metrics_example_test.go": `package metrics

func ExampleCollector() {
	// Output:
}

func ExampleRegistry_grouping() {
	// Output:
}
`,
	})

	kept, refusals, err := scanCustomTermGuardrails(
		context.Background(), discardLogger(), bare,
		[]string{"Collector", "Registry"}, "github.com/acme/widget",
	)
	require.NoError(t, err)

	assert.Contains(t, kept, "Collector", "F4: the original term must be kept")
	assert.Contains(t, kept, "ExampleCollector", "F4: the glued Example name must be auto-added")
	assert.Contains(t, kept, "Registry", "F4: the original term must be kept")
	assert.Contains(t, kept, "ExampleRegistry_grouping", "F4: the suffixed glued Example name must be auto-added")

	assert.False(t, containsRefusal(refusals, "Collector", "path-segment"))
	assert.False(t, containsRefusal(refusals, "Collector", "external-selector"))
	assert.False(t, containsRefusal(refusals, "Registry", "path-segment"))
	assert.False(t, containsRefusal(refusals, "Registry", "external-selector"))
	assert.Empty(t, refusals, "F4: auto-extend never refuses")
}

func TestGuardrail_ExternalSymbol_Refuses(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("guardrail fixture tests need a Unix git; GOOS=%s", runtime.GOOS)
	}

	// `dto` aliases the EXTERNAL module github.com/prometheus/client_model/go and
	// the file uses dto.Counter — masking the bare local Counter desyncs the
	// build. `Local` is a repo-local selector (local.Local) and must survive as
	// the negative control.
	bare := buildBareFixture(t, map[string]string{
		"go.mod":         "module github.com/acme/widget\n\ngo 1.24\n",
		"local/local.go": "package local\n\ntype Local struct{}\n",
		"metrics.go": `package metrics

import (
	dto "github.com/prometheus/client_model/go"

	"github.com/acme/widget/local"
)

type Counter struct{}

func use() {
	_ = dto.Counter{}
	_ = local.Local{}
}
`,
	})

	kept, refusals, err := scanCustomTermGuardrails(
		context.Background(), discardLogger(), bare,
		[]string{"Counter", "Local"}, "github.com/acme/widget",
	)
	require.NoError(t, err)

	// F5: Counter collides with the external dto package → refused.
	assert.NotContains(t, kept, "Counter", "F5: an external-selector term must be refused")
	assert.True(t, containsRefusal(refusals, "Counter", "external-selector"),
		"F5: expected an external-selector refusal for %q, got %+v", "Counter", refusals)

	// Negative control: Local is only ever a repo-local selector → survives.
	assert.Contains(t, kept, "Local", "F5 negative control: a repo-local selector must be kept")
	assert.False(t, containsRefusal(refusals, "Local", "external-selector"),
		"F5: a repo-local selector must NOT be refused")
}
