package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

const tenantUsage = `lethe-admin tenant — manage tenants

Usage:
  tenant create --slug <slug> --name <name>
  tenant list
  tenant delete --id <id>`

func runTenant(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, tenantUsage)
		return 2
	}
	switch args[0] {
	case "create":
		return runTenantCreate(ctx, args[1:], stdout, stderr)
	case "list":
		return runTenantList(ctx, args[1:], stdout, stderr)
	case "delete":
		return runTenantDelete(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, tenantUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "lethe-admin: unknown tenant verb %q\n\n%s\n", args[0], tenantUsage)
		return 2
	}
}

func runTenantCreate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tenant create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	slug := fs.String("slug", "", "tenant slug (unique, required)")
	name := fs.String("name", "", "tenant display name (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *slug == "" || *name == "" {
		fmt.Fprintln(stderr, "lethe-admin: tenant create requires --slug and --name")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	t, err := d.tenants.Create(ctx, tenancy.Tenant{Slug: *slug, Name: *name})
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "created tenant %s (slug=%s)\n", t.ID, t.Slug)
	return 0
}

func runTenantList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tenant list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	tenants, err := d.tenants.List(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSLUG\tNAME\tCREATED")
	for _, t := range tenants {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", t.ID, t.Slug, t.Name, fmtTime(t.CreatedAt))
	}
	w.Flush()
	return 0
}

func runTenantDelete(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tenant delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "tenant id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" {
		fmt.Fprintln(stderr, "lethe-admin: tenant delete requires --id")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	if err := d.tenants.Delete(ctx, *id); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "deleted tenant %s\n", *id)
	return 0
}
