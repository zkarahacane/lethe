package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
	"text/tabwriter"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

const repoUsage = `lethe-admin repo — manage proxied repositories

Usage:
  repo create --tenant <slug-or-id> --path <path> --upstream <https-url>
  repo list   --tenant <slug-or-id>
  repo delete --id <id>

--upstream must be an absolute https:// URL with a host (https-only policy).`

func runRepo(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, repoUsage)
		return 2
	}
	switch args[0] {
	case "create":
		return runRepoCreate(ctx, args[1:], stdout, stderr)
	case "list":
		return runRepoList(ctx, args[1:], stdout, stderr)
	case "delete":
		return runRepoDelete(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, repoUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "lethe-admin: unknown repo verb %q\n\n%s\n", args[0], repoUsage)
		return 2
	}
}

// validateUpstream enforces the project's https-only rule: the upstream must be
// an absolute URL with scheme https and a non-empty host.
func validateUpstream(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("--upstream is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("--upstream %q is not a valid URL: %w", raw, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("--upstream must use https (got scheme %q)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("--upstream %q is missing a host", raw)
	}
	return nil
}

func runRepoCreate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("repo create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tenantRef := fs.String("tenant", "", "tenant slug or id (required)")
	path := fs.String("path", "", "gateway-facing repo path (required)")
	upstream := fs.String("upstream", "", "upstream https URL (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *tenantRef == "" || *path == "" {
		fmt.Fprintln(stderr, "lethe-admin: repo create requires --tenant, --path and --upstream")
		return 2
	}
	if err := validateUpstream(*upstream); err != nil {
		fmt.Fprintf(stderr, "lethe-admin: %v\n", err)
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	tenantID, err := resolveTenant(ctx, d.tenants, *tenantRef)
	if err != nil {
		return fail(stderr, err)
	}
	rp, err := d.repos.Create(ctx, tenancy.Repo{TenantID: tenantID, Path: *path, Upstream: *upstream})
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "created repo %s (path=%s upstream=%s tenant=%s)\n", rp.ID, rp.Path, rp.Upstream, rp.TenantID)
	return 0
}

func runRepoList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("repo list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tenantRef := fs.String("tenant", "", "tenant slug or id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *tenantRef == "" {
		fmt.Fprintln(stderr, "lethe-admin: repo list requires --tenant")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	tenantID, err := resolveTenant(ctx, d.tenants, *tenantRef)
	if err != nil {
		return fail(stderr, err)
	}
	repos, err := d.repos.ListByTenant(ctx, tenantID)
	if err != nil {
		return fail(stderr, err)
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tPATH\tUPSTREAM\tCREATED")
	for _, rp := range repos {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", rp.ID, rp.Path, rp.Upstream, fmtTime(rp.CreatedAt))
	}
	w.Flush()
	return 0
}

func runRepoDelete(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("repo delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "repo id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" {
		fmt.Fprintln(stderr, "lethe-admin: repo delete requires --id")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	if err := d.repos.Delete(ctx, *id); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "deleted repo %s\n", *id)
	return 0
}
