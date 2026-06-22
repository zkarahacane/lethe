package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// fail prints an error to stderr (prefixed) and returns exit code 1.
func fail(stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "lethe-admin: error: %v\n", err)
	return 1
}

// resolveTenant accepts either a tenant slug or a tenant id. Precedence: the
// value is treated as a slug first; if no tenant has that slug, it is retried as
// an id. This favors operator ergonomics (slugs are the common case) while still
// accepting raw ids. It returns the resolved tenant id.
//
// The tenancy getters return (*T, found bool, err); a clean not-found is
// (nil, false, nil), so we branch on the boolean rather than a sentinel error.
func resolveTenant(ctx context.Context, ts tenantStore, ref string) (string, error) {
	if ref == "" {
		return "", errors.New("--tenant is required")
	}
	t, found, err := ts.GetBySlug(ctx, ref)
	if err != nil {
		return "", err
	}
	if found {
		return t.ID, nil
	}
	// Not a known slug: try it as an id.
	t, found, err = ts.GetByID(ctx, ref)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("no tenant with slug or id %q", ref)
	}
	return t.ID, nil
}

// parseScopes splits a comma-separated scope list, trimming blanks. An empty
// input yields a nil slice (no scopes).
func parseScopes(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseExpires interprets the --expires flag. It accepts either a Go duration
// relative to now (e.g. "720h", "30m") or an absolute RFC3339 timestamp (e.g.
// "2026-12-31T23:59:59Z"). An empty value means "no expiry" (nil). A duration is
// tried first; if that fails, an RFC3339 parse is attempted.
func parseExpires(raw string, now time.Time) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return nil, fmt.Errorf("--expires duration must be positive, got %q", raw)
		}
		t := now.Add(d)
		return &t, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return &t, nil
	}
	return nil, fmt.Errorf("--expires %q is neither a Go duration nor an RFC3339 timestamp", raw)
}

// fmtTime renders a timestamp for table output, using "-" for the zero value.
func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// fmtTimePtr renders an optional timestamp, using "-" for nil/zero.
func fmtTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// fmtScopes renders a scope slice for table output.
func fmtScopes(scopes []string) string {
	if len(scopes) == 0 {
		return "-"
	}
	return strings.Join(scopes, ",")
}
