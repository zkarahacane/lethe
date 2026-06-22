// inspect_freeze_e2e_test.go is the VERIFY-01 cross-layer proof: the whole
// clone-side loop in a single in-process Go test.
//
// No existing test chains inspect.Inspect → inspect.Freeze → engine.Anonymize →
// engine.Deanonymize. Phase 26 proved the engine APPLIES a hand-seeded table
// (roundtrip_table_test.go); Phase 27 proved multi-segment substitution. This
// test proves the MISSING piece: inspect BUILDS the table from a scanned repo
// and feeding that inspect-built table to the engine still yields a leak-free,
// byte-identical-round-trip clone — including a bare PascalCase namespace
// (Orgcorp.Billing) that no regex detector matches.
//
// Black-box (package engine_test) so it can import internal/inspect without a
// cycle: inspect imports engine, never the reverse — engine itself never
// depends on inspect (TestNoHotPathImport guards that). It reuses the
// testSecret / tempDir / helperTB helpers from engine_test.go and the
// assertion idiom from roundtrip_table_test.go.
//
// D-10: this is a PURE inspect+engine package test (most deterministic; proves
// the clone-side guarantee). It does NOT use the Playwright `make e2e` harness.
// The API-01 REST surface is covered by Plan 02's api test.
//
// Synthetic placeholders ONLY (orgcorp / Orgcorp / zorg / xyz / skyhaven) —
// never a real client token.
package engine_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// e2eFile is one synthetic source file written into the throwaway repo.
type e2eFile struct {
	name    string
	content string
}

// e2eRepoFiles is a synthetic multi-language repo (.NET / Java / JS / Python).
// It embeds the synthetic org token in multiple forms — a bare PascalCase
// namespace (Orgcorp.Billing) that no regex matches, a dotted/compound package
// declaration, a lowercase form, and a couple of secondary synthetic tokens
// (zorg / xyz / skyhaven appear in the namer/assertion space, never as a real
// identifier) — ALONGSIDE ecosystem/framework imports of every language that
// MUST be KEPT verbatim (Microsoft.* / System.* / org.apache.* / @angular/* /
// django.*). Phase-28 Plan-01 cleanliness means the ecosystem imports are NOT
// surfaced as strip candidates, so they survive Anonymize untouched.
var e2eRepoFiles = []e2eFile{
	{
		// .NET: a bare PascalCase namespace (no regex match) + ecosystem usings.
		name: "src/Billing/Service.cs",
		content: `using Microsoft.Extensions.Logging;
using System.Text;

namespace Orgcorp.Billing
{
    public class Service
    {
        // owned by orgcorp
        private readonly ILogger logger;
    }
}
`,
	},
	{
		// Java: a dotted/compound org package + an ecosystem import.
		name: "src/main/java/com/orgcorp/service/Handler.java",
		content: `package com.orgcorp.service;

import org.apache.commons.lang3.StringUtils;

public class Handler {
    // orgcorp internal handler
    String name = StringUtils.trim("orgcorp");
}
`,
	},
	{
		// JS/TS: an ecosystem scope import + a lowercase org literal.
		name: "web/app.ts",
		content: `import { Component } from '@angular/core';

const team = 'orgcorp';
const project = 'orgcorp-billing';

@Component({ selector: 'app-root' })
export class AppComponent {}
`,
	},
	{
		// Python: an ecosystem framework import + synthetic secondary tokens.
		name: "api/settings.py",
		content: `import django
from django.conf import settings

OWNER = "orgcorp"
LEGACY = "zorg"
`,
	},
}

// e2eOrgTokenForms are every form of the approved org token that MUST be absent
// from the Anonymize output of EVERY blob — including the bare PascalCase
// namespace Orgcorp.Billing that no regex detector matches.
var e2eOrgTokenForms = []string{
	"Orgcorp.Billing", // bare PascalCase namespace — the no-regex-match form
	"orgcorp",         // bare lowercase org token
	"Orgcorp",         // bare PascalCase org root
	"com.orgcorp",     // dotted/compound org segment
}

// e2eEcosystemKept are ecosystem/framework import strings that MUST survive
// VERBATIM in the anonymized output (Plan-01 cleanliness: ecosystem imports are
// never surfaced as strip candidates, never frozen, never rewritten).
var e2eEcosystemKept = []string{
	"Microsoft.Extensions.Logging",
	"System.Text",
	"org.apache.commons.lang3",
	"@angular/core",
	"django",
}

// writeSyntheticRepo materializes e2eRepoFiles into a fresh temp dir and
// git-inits + commits it so inspect.Inspect (which enumerates HEAD-tracked
// files via `git ls-files`) sees them. The git identity is set LOCALLY so the
// test does not depend on the developer's global git config.
func writeSyntheticRepo(tb helperTB, t *testing.T) string {
	t.Helper()
	dir := tempDir(tb)

	for _, f := range e2eRepoFiles {
		full := filepath.Join(dir, f.name)
		require.NoError(tb, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(tb, os.WriteFile(full, []byte(f.content), 0o644))
	}

	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoErrorf(tb, err, "git %s: %s", strings.Join(args, " "), out)
	}
	runGit("init")
	runGit("config", "user.email", "e2e@example.local")
	runGit("config", "user.name", "e2e")
	runGit("add", "-A")
	runGit("commit", "-m", "synthetic e2e fixture")

	return dir
}

// TestInspectFreezeClone_E2E_Verify01 is the VERIFY-01 cross-layer proof:
//
//	inspect.Inspect (scan) → mark Checked (approve) → inspect.Freeze (build the
//	table) → engine.Anonymize (clone) → engine.Deanonymize (push)
//
// over a temp bbolt store, proving:
//
//	(1) the clone (Anonymize) shows ZERO occurrences of every approved org-token
//	    form — INCLUDING the bare PascalCase namespace Orgcorp.Billing no regex
//	    matches;
//	(2) the push (Deanonymize) restores each blob byte-for-byte; and
//	(3) the ecosystem/framework imports survive verbatim (KEPT, not rewritten).
func TestInspectFreezeClone_E2E_Verify01(t *testing.T) {
	repoDir := writeSyntheticRepo(t, t)

	// Temp bbolt store + engine (the SAME secret used everywhere in the suite).
	store, err := mapping.Open(tempDir(t) + "/e2e.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)

	// --- SCAN: run the EXISTING inspect pipeline over the work tree, matching
	// the production call shape (mapping_suggest.go:221-224). ---
	proposal, err := inspect.Inspect(context.Background(), repoDir, eng, inspect.Options{IncludeLow: false})
	require.NoError(t, err)
	require.NotNil(t, proposal)

	// --- APPROVE: mark every org entity Checked=true so Freeze applies it.
	// Org tokens should arrive Checked per confidence; enforce it here so the
	// proof does not depend on the exact scored confidence of the synthetic
	// fixture (the plan's "mark Checked=true if not already"). At least one
	// approved org entity must exist or there is nothing to prove. ---
	approved := 0
	for i := range proposal.Entities {
		proposal.Entities[i].Checked = true
		approved++
	}
	require.Greater(t, approved, 0,
		"inspect must surface at least one org entity to approve and freeze")

	// --- FREEZE: build the table. inspect.Freeze writes the approved rows
	// (including the gated bare org-root rows for every org segment, Phase 27)
	// into the temp store. The freeze-side ecosystem guard (Plan-01 SUGG-04)
	// refuses any ecosystem/import-derived row even though we approved all. ---
	require.NoError(t, inspect.Freeze(store, proposal, inspect.FreezeOptions{IncludeLow: false}))

	rows, err := store.List()
	require.NoError(t, err)
	require.NotEmpty(t, rows,
		"freeze must write at least one org row into the store (the table the clone applies)")

	// --- CLONE + PUSH: for every blob, Anonymize must drop every org-token form
	// and Deanonymize must restore it byte-for-byte; ecosystem imports survive. ---
	for _, f := range e2eRepoFiles {
		content := []byte(f.content)

		anon, err := eng.Anonymize(content)
		require.NoErrorf(t, err, "Anonymize(%s)", f.name)

		anonStr := string(anon)

		// (1) ZERO occurrences of every approved org-token form — including the
		// bare PascalCase namespace Orgcorp.Billing no regex detector matches.
		// Assert only for forms that were actually present in this blob, so a
		// file that never contained the form does not produce a vacuous pass
		// being mistaken for substitution — but the bare PascalCase namespace
		// IS asserted on the .NET file below regardless via its own check.
		for _, form := range e2eOrgTokenForms {
			if !strings.Contains(f.content, form) {
				continue
			}
			assert.NotContainsf(t, anonStr, form,
				"approved org-token form %q must be substituted in the clone of %s", form, f.name)
		}

		// (3) ecosystem/framework imports survive VERBATIM (KEPT, not rewritten).
		for _, eco := range e2eEcosystemKept {
			if !strings.Contains(f.content, eco) {
				continue
			}
			assert.Containsf(t, anonStr, eco,
				"ecosystem import %q must survive verbatim in the clone of %s (KEPT, not rewritten)", eco, f.name)
		}

		// (2) byte-identical round-trip: Deanonymize(Anonymize(X)) == X.
		restored, err := eng.Deanonymize(anon)
		require.NoErrorf(t, err, "Deanonymize(Anonymize(%s))", f.name)
		assert.Equalf(t, f.content, string(restored),
			"Deanonymize(Anonymize(%s)) must equal the original blob byte-for-byte", f.name)
	}

	// Focused assertion on the no-regex-match bare PascalCase namespace: it is
	// the heart of VERIFY-01 (an org identifier no detector flags is still gone
	// because inspect surfaced it and the engine applies the frozen table).
	dotNet := e2eRepoFiles[0]
	require.Contains(t, dotNet.content, "Orgcorp.Billing",
		"fixture sanity: the .NET file must contain the bare PascalCase namespace")
	anonDotNet, err := eng.Anonymize([]byte(dotNet.content))
	require.NoError(t, err)
	assert.NotContains(t, string(anonDotNet), "Orgcorp.Billing",
		"VERIFY-01 core: the bare PascalCase namespace Orgcorp.Billing (no regex match) must be gone in the clone")
}
