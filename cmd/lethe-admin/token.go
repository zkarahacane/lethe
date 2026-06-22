package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

const tokenUsage = `lethe-admin token — manage personal access tokens (PATs)

Usage:
  token create --user <id> [--name <name>] [--scopes clone,push] [--expires <dur|RFC3339>]
  token list   --user <id>
  token revoke --id <id>

The raw token is printed exactly ONCE on create. Only its hash is stored; the
raw value cannot be recovered later.`

func runToken(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, tokenUsage)
		return 2
	}
	switch args[0] {
	case "create":
		return runTokenCreate(ctx, args[1:], stdout, stderr)
	case "list":
		return runTokenList(ctx, args[1:], stdout, stderr)
	case "revoke":
		return runTokenRevoke(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, tokenUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "lethe-admin: unknown token verb %q\n\n%s\n", args[0], tokenUsage)
		return 2
	}
}

func runTokenCreate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("token create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	userID := fs.String("user", "", "owning user id (required)")
	name := fs.String("name", "", "human label for the token")
	scopes := fs.String("scopes", "", "comma-separated scopes, e.g. clone,push")
	expires := fs.String("expires", "", "expiry as a Go duration (e.g. 720h) or RFC3339 timestamp")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *userID == "" {
		fmt.Fprintln(stderr, "lethe-admin: token create requires --user")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	expiresAt, err := parseExpires(*expires, d.now())
	if err != nil {
		return fail(stderr, err)
	}

	raw, err := d.genToken()
	if err != nil {
		return fail(stderr, err)
	}
	// Only the hash is ever persisted; the raw token is never stored.
	hash := d.hashToken(raw)

	t, err := d.tokens.Create(ctx, tenancy.Token{
		UserID:    *userID,
		TokenHash: hash,
		Name:      *name,
		Scopes:    parseScopes(*scopes),
		ExpiresAt: expiresAt,
	})
	if err != nil {
		return fail(stderr, err)
	}

	// Print the raw token EXACTLY ONCE, with a clear one-time notice. The hash
	// is never written to stdout.
	fmt.Fprintf(stdout, "created token %s (user=%s)\n", t.ID, t.UserID)
	fmt.Fprintln(stdout, "Store this token now. It will NOT be shown again:")
	fmt.Fprintln(stdout, raw)
	return 0
}

func runTokenList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("token list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	userID := fs.String("user", "", "owning user id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *userID == "" {
		fmt.Fprintln(stderr, "lethe-admin: token list requires --user")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	tokens, err := d.tokens.ListByUser(ctx, *userID)
	if err != nil {
		return fail(stderr, err)
	}
	// NOTE: the token hash is deliberately omitted from the output.
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tSCOPES\tCREATED\tLAST_USED\tEXPIRES")
	for _, t := range tokens {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			t.ID,
			fmtOrDash(t.Name),
			fmtScopes(t.Scopes),
			fmtTime(t.CreatedAt),
			fmtTimePtr(t.LastUsedAt),
			fmtTimePtr(t.ExpiresAt),
		)
	}
	w.Flush()
	return 0
}

func runTokenRevoke(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("token revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "token id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" {
		fmt.Fprintln(stderr, "lethe-admin: token revoke requires --id")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	if err := d.tokens.Delete(ctx, *id); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "revoked token %s\n", *id)
	return 0
}

// fmtOrDash renders an optional string field, using "-" when empty.
func fmtOrDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
