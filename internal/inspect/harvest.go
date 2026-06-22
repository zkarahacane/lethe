// Package inspect — harvest.go
//
// The additive cross-stack harvest stage (Phase 24). harvestCandidates walks the
// SAME HEAD-tracked file set as extractOccurrences, routes each file by mode
// (mode.go), and mines extra org-identifier candidates that the K8s-shaped
// engine.Detect path misses:
//
//   - modeCode: L0 shallow-structural code mention-detection
//     (extractCodeL0 → shouldDropL0 → decomposePath → shouldDropCand) — imports,
//     package/namespace declarations, dependency manifests (REQ-24-1).
//   - any non-skip mode: email-domain extraction (extractEmailDomains) — a
//     user@DOMAIN address contributes DOMAIN as an FQDN candidate (REQ-24-2).
//
// The harvested occurrences are merged into the occurrence stream in Inspect
// BEFORE filterOccurrences/aggregate, so they flow through the identical
// aggregate→classify→cluster→name→score pipeline as engine.Detect occurrences.
// This stage is ADDITIVE: it never touches the engine, freeze.go, or the
// Proposal DTO, and the whole inspect package stays off the hot path
// (TestNoHotPathImport).
//
// Determinism (CONTEXT risk — the spike prototype hit a map-order bug):
//   - files are walked in the sorted order returned by listTrackedFiles;
//   - within a file, harvested candidates preserve extraction order;
//   - harvested occurrences carry Start/End = 0 (advisory spans only — aggregate
//     keys on Value, and the downstream pipeline never relies on harvest spans).
package inspect

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zkarahacane/lethe/internal/engine"
)

// harvestCandidates walks the HEAD-tracked files of repoPath, routes each by
// mode, and returns the additive code/email occurrences for merging into the
// engine.Detect occurrence stream. ignoreGlobs applies the same letheignore
// filter as extractOccurrences so an operator-excluded file contributes nothing
// to either path.
//
// A single unreadable file logs a warning to stderr and the walk continues
// (mirroring extractOccurrences; one bad file must not abort the scan). No raw
// infrastructure value ever appears in an error/warning (T-24-02 / T-06.2-10).
func harvestCandidates(ctx context.Context, repoPath string, eng *engine.Engine, ignoreGlobs []string) ([]occurrence, error) {
	rels, err := listTrackedFiles(ctx, repoPath)
	if err != nil {
		return nil, err
	}

	var occs []occurrence

	// IaC corpus accumulated during the walk for the structured-naming /
	// repeated-token detector (REQ-24-4). iacValues holds the per-file structured-
	// code-shaped tokens (arm a); iacContents holds raw IaC text (arm b recurrence).
	// Both are keyed by repo-relative path so detectStructuredNaming iterates them
	// in sorted order (determinism).
	iacValues := map[string][]string{}
	iacContents := map[string]string{}

	for _, relPath := range rels {
		// Same letheignore gate as extractOccurrences.
		if matchesAnyIgnoreGlob(relPath, ignoreGlobs) {
			continue
		}

		absPath := filepath.Join(repoPath, relPath)
		info, statErr := os.Stat(absPath)
		if statErr != nil {
			fmt.Fprintf(os.Stderr, "inspect: skip <file>: stat error: %v\n", statErr)
			continue
		}
		// Route on size BEFORE reading so an oversized file is never loaded.
		mode := routeMode(relPath, int(info.Size()))
		if mode == modeSkip {
			continue
		}

		data, readErr := os.ReadFile(absPath)
		if readErr != nil {
			fmt.Fprintf(os.Stderr, "inspect: skip <file>: read error: %v\n", readErr)
			continue
		}
		// Binary gate: any NUL byte means non-text — skip (mirrors engine ENG-05).
		// Code/prose extraction on binary content would only yield garbage tokens.
		if isBinaryContent(data) {
			continue
		}
		content := string(data)

		var harvested []harvestCand

		// modeCode: L0 code mention-detection (imports/package/namespace/manifests).
		if mode == modeCode {
			for _, l0 := range extractCodeL0(relPath, content) {
				if shouldDropL0(l0) {
					continue
				}
				for _, c := range decomposePath(l0.raw, l0.category) {
					if shouldDropCand(c) {
						continue
					}
					harvested = append(harvested, c)
				}
			}
		}

		// modeCode + modeProse: RFC1918/RFC5737 IPv4 literal detection (REQ-24-3).
		// The IaC value-position IP detection stays in engine.Detect; this is the
		// inspect-layer code/prose arm (CONTEXT decision 5).
		if mode == modeCode || mode == modeProse {
			harvested = append(harvested, detectIPv4Literals(content)...)
		}

		// modeIaC: accumulate the corpus for the structured-naming / repeated-token
		// detector. Structured-code-shaped tokens feed arm (a); the raw content feeds
		// the arm (b) recurrence count. The detector runs once, after the walk.
		if mode == modeIaC {
			iacContents[relPath] = content
			if vals := extractStructuredValues(content); len(vals) > 0 {
				iacValues[relPath] = vals
			}
		}

		// any non-skip mode: email-domain extraction (REQ-24-2).
		harvested = append(harvested, extractEmailDomains(content)...)

		for _, c := range harvested {
			occs = append(occs, occurrence{
				Occurrence: engine.Occurrence{
					Value:    c.value,
					Category: c.category,
					// Advisory spans: the harvest does not track byte offsets; the
					// downstream pipeline keys on Value (+ File via aggregate), never
					// on Start/End for harvested candidates.
					Start: 0,
					End:   0,
				},
				File: relPath,
				// Phase-28 / D-01: copy the candidate's structural provenance.
				// Code-mode import/package/endpoint candidates carry provImport/
				// provPackage/provEndpoint (stamped in decomposePath); the IPv4 and
				// email-domain candidates appended above carry the zero value, which
				// is the explicit provNone default (their harvestCand literals set no
				// provenance — a non-code emit site is well-defined as provNone).
				provenance: c.provenance,
			})
		}
	}

	// --- Structured-naming / repeated-token detector (REQ-24-4) ---------------
	// Runs once over the accumulated IaC corpus. Surfaced codes (XYZ, recurring
	// non-dict acronyms) are AMBIGUOUS CategoryTerm candidates: they reach the
	// proposal but their weak frequency/spread resolves to ConfidenceLow (the
	// suggestion-only band). Attributed to a synthetic <structured> file so the
	// aggregate file-spread reflects "surfaced by the structured detector" without
	// claiming a specific source line.
	for _, c := range detectStructuredNaming(iacValues, iacContents) {
		occs = append(occs, occurrence{
			Occurrence: engine.Occurrence{
				Value:    c.value,
				Category: c.category,
				Start:    0,
				End:      0,
			},
			File: structuredNamingSourceTag,
			// Phase-28 / D-01: the structured-naming detector is a non-code emit
			// site — set the explicit default provenance (provNone). detectStructured
			// Naming builds bare term candidates with no structural origin, so they
			// must never be misread as import-derived by filterOccurrences.
			provenance: provNone,
		})
	}

	return occs, nil
}

// structuredNamingSourceTag is the synthetic file attribution for candidates
// surfaced by the structured-naming / repeated-token detector. It is not a real
// path; it is a stable marker so the aggregate keys these advisory candidates on
// a single deterministic "file" (they describe a corpus-level recurrence, not a
// single source position). The tag never appears in an error/Why string.
const structuredNamingSourceTag = "<structured-naming>"

// isBinaryContent reports whether data contains a NUL byte, the same cheap
// binary gate engine.Detect uses (ENG-05). A NUL byte is a reliable signal that
// the file is not text and should not be regex-scanned for code/email mentions.
func isBinaryContent(data []byte) bool {
	for _, b := range data {
		if b == 0 {
			return true
		}
	}
	return false
}
