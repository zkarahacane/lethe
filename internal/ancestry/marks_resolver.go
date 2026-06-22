package ancestry

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Clone-direction marks filenames, written by Runner.Run under the per-upstream
// MarksDir (internal/pipeline/runner.go:95-96). These are the CLONE-direction
// pair — the resolver MUST NOT read the push-direction "push-export-marks.txt"
// / "push-import-marks.txt" variants (runner.go:263-264), which carry the
// opposite SHA correspondence.
const (
	exportMarksName = "export-marks.txt" // mark → REAL upstream SHA
	importMarksName = "import-marks.txt" // mark → ANON SHA
)

// marksResolver is the default AncestryResolver backend. It holds only the
// per-upstream marksDir; the anon→real map is derived lazily per RealParent
// call by joining the two clone-direction marks files on mark-id. No globals;
// all state lives on the struct (mirrors mapping.BoltStore, mapping.go:23-27).
//
// Reading lazily per-call is acceptable for v1: the maps are small (one entry
// per cloned commit) and RealParent is on the push path, which is already a
// multi-step git operation. No caching complexity is added.
type marksResolver struct {
	marksDir string
}

// RealParent joins <marksDir>/export-marks.txt (mark → realSHA) and
// <marksDir>/import-marks.txt (mark → anonSHA) on mark-id to derive
// anonToReal[anonSHA] = realSHA, then looks up the requested anonSHA. It is the
// inverse of internal/gateway/shadow.go parsePushImportMarks.
//
// Return contract:
//   - both files present and anonSHA in the join → (realSHA, true, nil)
//   - anonSHA absent from the join                → ("", false, nil)
//   - either marks file missing (os.IsNotExist, e.g. cache invalidation wiped
//     it before the first clone)                   → ("", false, nil) cleanly,
//     so the push handler can REJECT an UPDATE rather than flatten (D-02).
//   - a genuinely corrupt/unreadable marks file   → ("", false, error) wrapped
//     "ancestry: ...".
func (r *marksResolver) RealParent(anonSHA string) (realSHA string, found bool, err error) {
	exportPath := filepath.Join(r.marksDir, exportMarksName)
	importPath := filepath.Join(r.marksDir, importMarksName)

	exp, err := parseMarksFile(exportPath) // mark → realSHA
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("ancestry: read export marks %s: %w", exportPath, err)
	}
	imp, err := parseMarksFile(importPath) // mark → anonSHA
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("ancestry: read import marks %s: %w", importPath, err)
	}

	// Join on mark-id: for each (mark → realSHA), if the same mark maps to an
	// anonSHA in the import side, record anonToReal[anonSHA] = realSHA.
	for mark, real := range exp {
		if anon, ok := imp[mark]; ok && anon == anonSHA {
			return real, true, nil
		}
	}
	return "", false, nil
}

// Record is a no-op for the marks-derived backend: the clone-direction marks
// files ARE the record. Returns nil so callers can invoke it uniformly across
// backends.
func (r *marksResolver) Record(anonSHA, realSHA string) error {
	_ = anonSHA
	_ = realSHA
	return nil
}

// Close releases held resources. The marks-join backend holds none, so Close
// returns nil.
func (r *marksResolver) Close() error {
	return nil
}

// parseMarksFile reads a single fast-export/fast-import marks file and returns a
// mark → sha map. It is generalized from internal/gateway/shadow.go
// parseMarksFile (the proven defensive parser):
//
//   - The os.IsNotExist error is returned UNWRAPPED so the caller can
//     distinguish "no marks yet / wiped" from a genuine parse/IO failure.
//   - Blank lines and lines beginning with '#' are skipped.
//   - The expected line shape is ":<mark> <sha1>"; any line that does not split
//     into exactly two fields is skipped rather than panicking (never trusts a
//     partial line — T-06.1-03-T tampering mitigation).
//   - The leading ':' on the mark is stripped.
func parseMarksFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err // includes os.IsNotExist — caller inspects it
	}
	defer f.Close()

	out := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Expected: ":<mark> <sha1>" — split into exactly two fields.
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue // malformed line — skip, never panic
		}
		mark := strings.TrimPrefix(fields[0], ":")
		out[mark] = fields[1]
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
