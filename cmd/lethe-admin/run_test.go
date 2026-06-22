package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// runArgs is a helper that drives run() with fresh buffers.
func runArgs(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRun_NoArgs_PrintsUsageToStderr(t *testing.T) {
	code, out, errb := runArgs(t)
	require.Equal(t, 2, code)
	require.Empty(t, out)
	require.Contains(t, errb, "lethe-admin")
	require.Contains(t, errb, "Usage:")
}

func TestRun_Help_PrintsUsageToStdout(t *testing.T) {
	for _, arg := range []string{"-h", "--help", "help"} {
		code, out, errb := runArgs(t, arg)
		require.Equal(t, 0, code, arg)
		require.Contains(t, out, "Usage:", arg)
		require.Empty(t, errb, arg)
	}
}

func TestRun_UnknownCommand(t *testing.T) {
	code, out, errb := runArgs(t, "bogus")
	require.Equal(t, 2, code)
	require.Empty(t, out)
	require.Contains(t, errb, `unknown command "bogus"`)
}

func TestRun_UnknownVerb(t *testing.T) {
	code, _, errb := runArgs(t, "tenant", "frobnicate")
	require.Equal(t, 2, code)
	require.Contains(t, errb, `unknown tenant verb "frobnicate"`)
}

func TestRun_NounWithoutVerb_PrintsNounUsage(t *testing.T) {
	for _, noun := range []string{"tenant", "user", "token", "repo", "grant"} {
		code, _, errb := runArgs(t, noun)
		require.Equal(t, 2, code, noun)
		require.Contains(t, errb, "Usage:", noun)
	}
}

func TestTenant_CreateListDelete(t *testing.T) {
	f := newFakeStores()
	restore := f.install()
	defer restore()

	code, out, _ := runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme Inc")
	require.Equal(t, 0, code)
	require.Contains(t, out, "created tenant ten-1")
	require.Contains(t, out, "slug=acme")

	code, out, _ = runArgs(t, "tenant", "list")
	require.Equal(t, 0, code)
	require.Contains(t, out, "ten-1")
	require.Contains(t, out, "acme")
	require.Contains(t, out, "Acme Inc")
	require.Contains(t, out, "ID")

	code, out, _ = runArgs(t, "tenant", "delete", "--id", "ten-1")
	require.Equal(t, 0, code)
	require.Contains(t, out, "deleted tenant ten-1")

	require.Empty(t, f.tenants)
}

func TestTenant_CreateMissingFlags(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	code, _, errb := runArgs(t, "tenant", "create", "--slug", "acme")
	require.Equal(t, 2, code)
	require.Contains(t, errb, "--slug and --name")
}

func TestTenant_DeleteNotFound(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	// Deleting an absent id is an idempotent no-op success, mirroring
	// tenancy.TenantRepo.Delete (SQL DELETE affecting zero rows is not an
	// error). All lethe-admin delete verbs share this contract.
	code, out, _ := runArgs(t, "tenant", "delete", "--id", "missing")
	require.Equal(t, 0, code)
	require.Contains(t, out, "deleted tenant missing")
}

func TestUser_ResolveTenantBySlug(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	code, out, _ := runArgs(t, "user", "create", "--tenant", "acme", "--email", "a@b.io")
	require.Equal(t, 0, code)
	require.Contains(t, out, "created user usr-1")
	require.Contains(t, out, "role=member") // default role
	require.Len(t, f.users, 1)
	require.Equal(t, "ten-1", f.users[0].TenantID, "slug must resolve to tenant id")
}

func TestUser_ResolveTenantByID(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	code, out, _ := runArgs(t, "user", "create", "--tenant", "ten-1", "--email", "a@b.io", "--role", "admin")
	require.Equal(t, 0, code)
	require.Contains(t, out, "role=admin")
	require.Equal(t, "ten-1", f.users[0].TenantID, "id must resolve to itself")
}

func TestUser_ResolveTenantUnknown(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	code, _, errb := runArgs(t, "user", "create", "--tenant", "nope", "--email", "a@b.io")
	require.Equal(t, 1, code)
	require.Contains(t, errb, `no tenant with slug or id "nope"`)
}

func TestUser_InvalidRole(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	code, _, errb := runArgs(t, "user", "create", "--tenant", "x", "--email", "a@b.io", "--role", "superadmin")
	require.Equal(t, 2, code)
	require.Contains(t, errb, "invalid --role")
}

func TestRepo_HTTPSValidation(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	// http rejected
	code, _, errb := runArgs(t, "repo", "create", "--tenant", "acme", "--path", "p", "--upstream", "http://x.io/r.git")
	require.Equal(t, 2, code)
	require.Contains(t, errb, "must use https")

	// garbage rejected
	code, _, errb = runArgs(t, "repo", "create", "--tenant", "acme", "--path", "p", "--upstream", "not a url")
	require.Equal(t, 2, code)
	require.Contains(t, errb, "https")

	// https accepted
	code, out, _ := runArgs(t, "repo", "create", "--tenant", "acme", "--path", "p", "--upstream", "https://github.com/o/r.git")
	require.Equal(t, 0, code)
	require.Contains(t, out, "created repo repo-1")
	require.Len(t, f.repos, 1)
}

func TestRepo_ListAndDelete(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")
	_, _, _ = runArgs(t, "repo", "create", "--tenant", "acme", "--path", "p", "--upstream", "https://github.com/o/r.git")

	code, out, _ := runArgs(t, "repo", "list", "--tenant", "acme")
	require.Equal(t, 0, code)
	require.Contains(t, out, "repo-1")
	require.Contains(t, out, "https://github.com/o/r.git")

	code, out, _ = runArgs(t, "repo", "delete", "--id", "repo-1")
	require.Equal(t, 0, code)
	require.Contains(t, out, "deleted repo repo-1")
	require.Empty(t, f.repos)
}

func TestGrant_CreateListDelete(t *testing.T) {
	f := newFakeStores()
	defer f.install()()

	code, out, _ := runArgs(t, "grant", "create", "--user", "usr-1", "--repo", "repo-1", "--permission", "write")
	require.Equal(t, 0, code)
	require.Contains(t, out, "created grant grant-1")
	require.Contains(t, out, "permission=write")

	code, out, _ = runArgs(t, "grant", "list", "--user", "usr-1")
	require.Equal(t, 0, code)
	require.Contains(t, out, "grant-1")
	require.Contains(t, out, "write")

	code, out, _ = runArgs(t, "grant", "delete", "--id", "grant-1")
	require.Equal(t, 0, code)
	require.Contains(t, out, "deleted grant grant-1")
	require.Empty(t, f.grants)
}

func TestGrant_InvalidPermission(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	code, _, errb := runArgs(t, "grant", "create", "--user", "u", "--repo", "r", "--permission", "owner")
	require.Equal(t, 2, code)
	require.Contains(t, errb, "invalid permission")
}

func TestParseExpires(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// empty -> nil
	got, err := parseExpires("", base)
	require.NoError(t, err)
	require.Nil(t, got)

	// duration -> base+dur
	got, err = parseExpires("24h", base)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, base.Add(24*time.Hour), *got)

	// RFC3339 absolute
	got, err = parseExpires("2026-12-31T23:59:59Z", base)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, 2026, got.Year())
	require.Equal(t, 12, int(got.Month()))

	// negative duration rejected
	_, err = parseExpires("-1h", base)
	require.Error(t, err)
	require.Contains(t, err.Error(), "positive")

	// garbage rejected
	_, err = parseExpires("soon", base)
	require.Error(t, err)
	require.Contains(t, err.Error(), "neither")
}

func TestParseScopesTable(t *testing.T) {
	require.Nil(t, parseScopes(""))
	require.Nil(t, parseScopes("  ,  "))
	require.Equal(t, []string{"clone", "push"}, parseScopes("clone,push"))
	require.Equal(t, []string{"clone", "push"}, parseScopes(" clone , push "))
}

func TestValidateUpstream(t *testing.T) {
	require.NoError(t, validateUpstream("https://github.com/o/r.git"))
	require.Error(t, validateUpstream(""))
	require.Error(t, validateUpstream("http://x/r"))
	require.Error(t, validateUpstream("ssh://git@x/r"))
	require.Error(t, validateUpstream("https://")) // no host
	require.Error(t, validateUpstream("://bad"))
}
