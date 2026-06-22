// Package inspect — ignore.go
//
// ignoreMatcher is a small, dependency-free, gitignore/glob-ish path matcher
// used by extractOccurrences to skip noisy or dependency files (vendored deps,
// lockfiles, Dockerfiles, generated code) BEFORE running engine.Detect on them.
//
// # Why hand-rolled
//
// stdlib path.Match does NOT support the `**` (globstar) operator, which is the
// single most useful pattern for ignoring whole subtrees (e.g. "vendor/**",
// "third_party/**") and recursive suffix globs ("**/*.lock"). Rather than pull
// in a new dependency (project anti-goal: no new external deps), this file
// implements a minimal `**`-aware segment matcher.
//
// # Matching semantics (gitignore-ish)
//
//   - A pattern is matched against a repo-relative, slash-separated path
//     (as produced by `git ls-files`).
//   - If the pattern contains a '/', it is matched against the FULL path.
//   - If the pattern contains NO '/', it is matched against the BASENAME only
//     (e.g. "Dockerfile*" matches "build/Dockerfile.prod"; "*.pb.go" matches
//     "api/v1/types.pb.go").
//   - Within a single path segment, the stdlib path.Match metacharacters apply
//     (`*` matches any run of non-separator characters, `?` matches one, and
//     `[…]` character classes). The separator '/' is never matched by `*`/`?`.
//   - `**` matches zero or more whole path segments (including across '/'),
//     so "vendor/**" matches "vendor/x" and "vendor/a/b/c", and "**/*.lock"
//     matches "go.lock" and "a/b/go.lock".
//
// All matching is pure and deterministic — no I/O, no globals.
package inspect

import (
	"path"
	"strings"
)

// matchesAnyIgnoreGlob reports whether relPath (a repo-relative, slash-separated
// path) matches any pattern in globs. An empty/blank pattern never matches.
// A nil/empty globs slice means "ignore nothing" (full back-compat).
func matchesAnyIgnoreGlob(relPath string, globs []string) bool {
	if len(globs) == 0 {
		return false
	}
	for _, g := range globs {
		if matchIgnoreGlob(g, relPath) {
			return true
		}
	}
	return false
}

// matchIgnoreGlob reports whether the single pattern matches relPath following
// the semantics documented at the top of this file.
//
// A blank pattern matches nothing (defensive against empty config lines).
func matchIgnoreGlob(pattern, relPath string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}

	// Normalize: collapse any leading "./" and trim a single leading "/" so that
	// "/vendor/**" and "vendor/**" behave identically (gitignore treats a leading
	// slash as "anchored to repo root", which is already our only matching base).
	pattern = strings.TrimPrefix(pattern, "./")
	pattern = strings.TrimPrefix(pattern, "/")

	target := relPath
	// No '/' in the pattern → match against the basename only.
	if !strings.Contains(pattern, "/") {
		target = path.Base(relPath)
	}

	return matchSegments(strings.Split(pattern, "/"), strings.Split(target, "/"))
}

// matchSegments matches a slice of pattern segments against a slice of path
// segments, treating a "**" pattern segment as "zero or more path segments".
// Non-"**" segments are matched against a single path segment via path.Match.
//
// The algorithm is a standard recursive globstar matcher:
//   - "**" tries to consume 0..N leading path segments, recursing on the rest.
//   - any other segment must match exactly one path segment (via path.Match).
func matchSegments(pat, name []string) bool {
	// Both exhausted → match.
	if len(pat) == 0 {
		return len(name) == 0
	}

	head := pat[0]

	if head == "**" {
		// Collapse consecutive "**" segments (they are equivalent to one).
		rest := pat[1:]
		for len(rest) > 0 && rest[0] == "**" {
			rest = rest[1:]
		}
		// A TRAILING "**" (e.g. "vendor/**") matches the CONTENTS of the prefix
		// directory — it requires at least one remaining path segment, so it
		// matches "vendor/x" but NOT a file literally named "vendor". This is the
		// gitignore convention for a "/**" suffix.
		if len(rest) == 0 {
			return len(name) >= 1
		}
		// A MIDDLE "**" (e.g. "third_party/**/BUILD") may consume ZERO or more
		// leading path segments: try to match the remainder at every suffix.
		for i := 0; i <= len(name); i++ {
			if matchSegments(rest, name[i:]) {
				return true
			}
		}
		return false
	}

	// Non-globstar segment must match exactly one path segment.
	if len(name) == 0 {
		return false
	}
	ok, err := path.Match(head, name[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(pat[1:], name[1:])
}
