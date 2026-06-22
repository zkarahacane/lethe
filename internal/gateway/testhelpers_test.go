package gateway

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// mkdirAll is a thin wrapper over os.MkdirAll(0700) used by the
// stubCacheRunner to materialise a fake bare.git directory on the
// happy path. Kept in a separate test file so the cgi_test.go stays
// focused on serveCGI assertions.
func mkdirAll(dir string) error {
	return os.MkdirAll(dir, 0o700)
}

// readSource reads a production file from the current package directory
// for grep-gate assertions (D-02 / D-10 invariants). It runs from the
// gateway package's test cwd so relative paths resolve to the source
// files.
func readSource(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	require.NoError(t, err, "must be able to read source file %q", name)
	return string(b)
}

// stripCommentLines removes line-comment-only lines from Go source for
// grep-gate assertions that distinguish documentation from code.
// Trailing line comments on a code line are also dropped (everything
// after //). Block comments are removed line-by-line for any line that
// is fully inside a /* */ region.
//
// This is deliberately simple — it is sufficient for the grep gates
// (which test absence of specific identifiers in code) and avoids
// pulling in a real Go parser.
func stripCommentLines(src string) string {
	var out strings.Builder
	inBlock := false
	for _, line := range strings.Split(src, "\n") {
		trim := strings.TrimSpace(line)
		// Block-comment handling.
		if inBlock {
			if idx := strings.Index(line, "*/"); idx >= 0 {
				inBlock = false
				// keep anything after */ on this line
				line = line[idx+2:]
				trim = strings.TrimSpace(line)
			} else {
				continue
			}
		}
		if strings.HasPrefix(trim, "/*") && !strings.Contains(trim, "*/") {
			inBlock = true
			continue
		}
		// Line-comment handling.
		if strings.HasPrefix(trim, "//") {
			continue
		}
		// Strip trailing line comment from a code line.
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		out.WriteString(line)
		out.WriteString("\n")
	}
	return out.String()
}
