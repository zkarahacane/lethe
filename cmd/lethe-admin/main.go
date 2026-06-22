// Command lethe-admin is the operator bootstrap CLI for Lethe's management
// plane. It performs CRUD over tenants, users, tokens, repos, and grants
// DIRECTLY against Postgres (not via the REST API), so it can create the first
// tenant/user/token before any API credential exists.
//
// Connection is configured exclusively through libpq PG* environment variables
// (PGHOST, PGPORT, PGUSER, PGPASSWORD, PGDATABASE, PGSSLMODE). PGHOST and
// PGDATABASE are required; the rest fall back to libpq defaults. Migrations run
// automatically at startup, so the CLI is safe against a fresh database.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
)

func main() {
	ctx := context.Background()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// run is the testable entry point: it returns a process exit code and writes
// only to the supplied writers. Tests drive it with fake stores by overriding
// openDeps; production opens a real pool.
//
// It dispatches a two-level "<noun> <verb>" grammar:
//
//	tenant create|list|delete
//	user   create|list|delete
//	token  create|list|revoke
//	repo   create|list|delete
//	grant  create|list|delete
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "tenant":
		return runTenant(ctx, args[1:], stdout, stderr)
	case "user":
		return runUser(ctx, args[1:], stdout, stderr)
	case "token":
		return runToken(ctx, args[1:], stdout, stderr)
	case "repo":
		return runRepo(ctx, args[1:], stdout, stderr)
	case "grant":
		return runGrant(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "lethe-admin: unknown command %q\n\n%s\n", args[0], usage)
		return 2
	}
}

// openDeps establishes data-access dependencies for a subcommand. It is a
// package-level variable so tests can swap in fakes without a database. The
// returned cleanup is always non-nil and safe to call.
var openDeps = func(ctx context.Context) (*deps, func(), error) {
	pool, err := openPool(ctx)
	if err != nil {
		return nil, func() {}, err
	}
	return depsFromPool(pool), pool.Close, nil
}

const usage = `lethe-admin — Lethe management-plane operator CLI

Connects DIRECTLY to Postgres via libpq PG* env vars (PGHOST and PGDATABASE
required; PGPORT/PGUSER/PGPASSWORD/PGSSLMODE optional). Runs migrations at
startup. Use this to bootstrap the first tenant, user, and token.

Usage:
  lethe-admin <noun> <verb> [flags]

Tenants:
  tenant create --slug <slug> --name <name>
  tenant list
  tenant delete --id <id>

Users:
  user create --tenant <slug-or-id> --email <email> [--role admin|member] [--password <password>]
  user list   --tenant <slug-or-id>
  user delete --id <id>

Tokens (personal access tokens):
  token create --user <id> [--name <name>] [--scopes clone,push] [--expires <dur|RFC3339>]
  token list   --user <id>
  token revoke --id <id>

Repos:
  repo create --tenant <slug-or-id> --path <path> --upstream <https-url>
  repo list   --tenant <slug-or-id>
  repo delete --id <id>

Grants:
  grant create --user <id> --repo <id> --permission read|write
  grant list   --user <id>
  grant delete --id <id>

Other:
  help          Show this help

--tenant accepts a slug OR an id: a slug lookup is tried first, and on a
not-found result the value is treated as an id.`
