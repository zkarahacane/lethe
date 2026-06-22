package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

const grantUsage = `lethe-admin grant — manage user-to-repo permission grants

Usage:
  grant create --user <id> --repo <id> --permission read|write
  grant list   --user <id>
  grant delete --id <id>`

func runGrant(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, grantUsage)
		return 2
	}
	switch args[0] {
	case "create":
		return runGrantCreate(ctx, args[1:], stdout, stderr)
	case "list":
		return runGrantList(ctx, args[1:], stdout, stderr)
	case "delete":
		return runGrantDelete(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, grantUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "lethe-admin: unknown grant verb %q\n\n%s\n", args[0], grantUsage)
		return 2
	}
}

func runGrantCreate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("grant create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	userID := fs.String("user", "", "user id (required)")
	repoID := fs.String("repo", "", "repo id (required)")
	perm := fs.String("permission", "", "permission: read or write (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *userID == "" || *repoID == "" || *perm == "" {
		fmt.Fprintln(stderr, "lethe-admin: grant create requires --user, --repo and --permission")
		return 2
	}
	p, err := tenancy.ParsePermission(*perm)
	if err != nil {
		fmt.Fprintf(stderr, "lethe-admin: %v\n", err)
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	g, err := d.grants.Create(ctx, tenancy.Grant{UserID: *userID, RepoID: *repoID, Permission: p})
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "created grant %s (user=%s repo=%s permission=%s)\n", g.ID, g.UserID, g.RepoID, g.Permission)
	return 0
}

func runGrantList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("grant list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	userID := fs.String("user", "", "user id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *userID == "" {
		fmt.Fprintln(stderr, "lethe-admin: grant list requires --user")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	grants, err := d.grants.ListByUser(ctx, *userID)
	if err != nil {
		return fail(stderr, err)
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tREPO\tPERMISSION\tCREATED")
	for _, g := range grants {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", g.ID, g.RepoID, g.Permission, fmtTime(g.CreatedAt))
	}
	w.Flush()
	return 0
}

func runGrantDelete(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("grant delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "grant id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" {
		fmt.Fprintln(stderr, "lethe-admin: grant delete requires --id")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	if err := d.grants.Delete(ctx, *id); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "deleted grant %s\n", *id)
	return 0
}
