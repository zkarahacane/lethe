package api

import (
	"context"
	"sync"
	"time"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// In-memory fakes for the consumer-defined service interfaces and the
// auth.TokenResolver. They are map-backed and mutex-guarded so the handler
// tests run fast and hermetically with no Docker or database. Their method
// signatures mirror the real tenancy repos exactly (three-value getters with a
// found bool; FindByHash returning token/user/tenant).

// --- tenants ---

type fakeTenants struct {
	mu   sync.Mutex
	data map[string]tenancy.Tenant
	seq  int
}

func newFakeTenants() *fakeTenants { return &fakeTenants{data: map[string]tenancy.Tenant{}} }

func (f *fakeTenants) Create(_ context.Context, t tenancy.Tenant) (*tenancy.Tenant, error) {
	if t.Slug == "" {
		return nil, errValidation("tenant slug is required")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.ID == "" {
		f.seq++
		t.ID = idf("tenant", f.seq)
	}
	t.CreatedAt = time.Now()
	f.data[t.ID] = t
	out := t
	return &out, nil
}

func (f *fakeTenants) GetByID(_ context.Context, id string) (*tenancy.Tenant, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.data[id]
	if !ok {
		return nil, false, nil
	}
	out := t
	return &out, true, nil
}

// GetBySlug resolves a tenant by slug, mirroring the real
// TenantRepo.GetBySlug single-row lookup (IN-01: the login path resolves the
// tenant by slug without a full List scan). A miss returns (nil, false, nil).
func (f *fakeTenants) GetBySlug(_ context.Context, slug string) (*tenancy.Tenant, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.data {
		if t.Slug == slug {
			out := t
			return &out, true, nil
		}
	}
	return nil, false, nil
}

func (f *fakeTenants) List(_ context.Context) ([]tenancy.Tenant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]tenancy.Tenant, 0, len(f.data))
	for _, t := range f.data {
		out = append(out, t)
	}
	return out, nil
}

func (f *fakeTenants) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, id)
	return nil
}

// --- users ---

type fakeUsers struct {
	mu   sync.Mutex
	data map[string]tenancy.User
	seq  int
	// passwordHashes records the argon2id PHC hash SetPasswordHash persisted per
	// user id, mirroring the real users.password_hash column. A user id absent
	// from the map has a NULL hash (no local password). Only the hash is recorded
	// here — never a raw password.
	passwordHashes map[string]string
}

func newFakeUsers() *fakeUsers {
	return &fakeUsers{data: map[string]tenancy.User{}, passwordHashes: map[string]string{}}
}

func (f *fakeUsers) Create(_ context.Context, u tenancy.User) (*tenancy.User, error) {
	if u.TenantID == "" || u.Email == "" {
		return nil, errValidation("user tenant_id/email is required")
	}
	if u.Role == "" {
		u.Role = "member"
	}
	// Mirror the real UserRepo.Create default: a user with no explicit status is
	// "active" (an invited user is created "pending" explicitly). The login status
	// gate (WR-02) reads Status, so the fake must default it like the DB does.
	if u.Status == "" {
		u.Status = "active"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if u.ID == "" {
		f.seq++
		u.ID = idf("user", f.seq)
	}
	u.CreatedAt = time.Now()
	f.data[u.ID] = u
	out := u
	return &out, nil
}

func (f *fakeUsers) GetByID(_ context.Context, id string) (*tenancy.User, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.data[id]
	if !ok {
		return nil, false, nil
	}
	out := u
	return &out, true, nil
}

// GetByEmailGlobal scans the fake's data map for a user with the given email,
// IGNORING tenant — mirroring the real UserRepo.GetByEmailGlobal global-identity
// lookup (the migration-0009 collision guard makes the email unambiguous, so the
// fake returns the first match). A miss returns (nil, false, nil).
func (f *fakeUsers) GetByEmailGlobal(_ context.Context, email string) (*tenancy.User, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.data {
		if u.Email == email {
			out := u
			return &out, true, nil
		}
	}
	return nil, false, nil
}

func (f *fakeUsers) ListByTenant(_ context.Context, tenantID string) ([]tenancy.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tenancy.User
	for _, u := range f.data {
		if u.TenantID == tenantID {
			out = append(out, u)
		}
	}
	return out, nil
}

// SetStatus flips a user's lifecycle status in place (invite-accept: pending ->
// active), mirroring the real UserRepo.SetStatus single-column UPDATE. A missing
// id is a no-op (no error), matching the store's UPDATE-affecting-zero-rows shape.
func (f *fakeUsers) SetStatus(_ context.Context, id, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.data[id]; ok {
		u.Status = status
		f.data[id] = u
	}
	return nil
}

// SetRole flips a user's role in place (admin↔member, BL-05), mirroring the real
// UserRepo.SetRole single-column UPDATE. A missing id is a no-op (no error),
// matching the store's UPDATE-affecting-zero-rows shape.
func (f *fakeUsers) SetRole(_ context.Context, id, role string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.data[id]; ok {
		u.Role = role
		f.data[id] = u
	}
	return nil
}

// SetPasswordHash records the argon2id PHC hash for a user id, mirroring the
// real UserRepo.SetPasswordHash single-column UPDATE. A missing id is a no-op
// (no error), matching the store's UPDATE-affecting-zero-rows shape. It stores
// ONLY the hash, never a raw password.
func (f *fakeUsers) SetPasswordHash(_ context.Context, id, hash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.passwordHashes[id] = hash
	return nil
}

// SetDefaultTenant sets a user's default_tenant_id in place (TEN-02), mirroring
// the real UserRepo.SetDefaultTenant single-column UPDATE. A missing id is a
// no-op (no error), matching the store's UPDATE-affecting-zero-rows shape. tenantID
// "" clears the default (SQL NULL).
func (f *fakeUsers) SetDefaultTenant(_ context.Context, id, tenantID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.data[id]; ok {
		u.DefaultTenantID = tenantID
		f.data[id] = u
	}
	return nil
}

func (f *fakeUsers) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, id)
	return nil
}

// --- tokens ---

type fakeTokens struct {
	mu   sync.Mutex
	data map[string]tenancy.Token
	seq  int
	// users/tenants back FindByHash so it can join a token hash to its owner and
	// tenant (the real TokenRepo.FindByHash does this in one SQL join). Wired by
	// newTestEnv; nil-safe (FindByHash degrades to token-only when unset).
	users   *fakeUsers
	tenants *fakeTenants
}

func newFakeTokens() *fakeTokens { return &fakeTokens{data: map[string]tenancy.Token{}} }

func (f *fakeTokens) Create(_ context.Context, t tenancy.Token) (*tenancy.Token, error) {
	if t.UserID == "" || t.TokenHash == "" {
		return nil, errValidation("token user_id/hash is required")
	}
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.ID == "" {
		f.seq++
		t.ID = idf("token", f.seq)
	}
	t.CreatedAt = time.Now()
	f.data[t.ID] = t
	out := t
	return &out, nil
}

func (f *fakeTokens) GetByID(_ context.Context, id string) (*tenancy.Token, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.data[id]
	if !ok {
		return nil, false, nil
	}
	out := t
	return &out, true, nil
}

func (f *fakeTokens) ListByUser(_ context.Context, userID string) ([]tenancy.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tenancy.Token
	for _, t := range f.data {
		if t.UserID == userID {
			out = append(out, t)
		}
	}
	return out, nil
}

// ListByTenant returns every token whose owning user belongs to tenantID,
// joining through the user fake (tokens carry no tenant column) so a token owned
// by another tenant's user is never returned — the same cross-tenant guarantee
// the real TokenRepo.ListByTenant gets from its JOIN users / WHERE u.tenant_id
// clause. It is nil-safe on f.users: when the join fake is not wired (a bare
// newFakeTokens() used by the SPA/construction tests), it degrades to an empty
// result rather than nil-panicking — the same defensive shape as FindByHash.
func (f *fakeTokens) ListByTenant(_ context.Context, tenantID string) ([]tenancy.Token, error) {
	f.mu.Lock()
	toks := make([]tenancy.Token, 0, len(f.data))
	for _, t := range f.data {
		toks = append(toks, t)
	}
	f.mu.Unlock()

	if f.users == nil {
		return nil, nil
	}

	var out []tenancy.Token
	for _, t := range toks {
		u, found, _ := f.users.GetByID(context.Background(), t.UserID)
		if found && u.TenantID == tenantID {
			out = append(out, t)
		}
	}
	return out, nil
}

// FindByHash resolves a token hash to (token, user, tenant), joining through the
// user and tenant fakes exactly like the real TokenRepo.FindByHash. Wired by
// newTestEnv (users/tenants set) so the invite-accept redeem path is exercisable
// hermetically. A miss returns (nil, nil, nil, nil), never an error.
func (f *fakeTokens) FindByHash(_ context.Context, hash string) (*tenancy.Token, *tenancy.User, *tenancy.Tenant, error) {
	f.mu.Lock()
	var tok *tenancy.Token
	for _, t := range f.data {
		if t.TokenHash == hash {
			cp := t
			tok = &cp
			break
		}
	}
	f.mu.Unlock()
	if tok == nil {
		return nil, nil, nil, nil
	}
	if f.users == nil || f.tenants == nil {
		return tok, nil, nil, nil
	}
	u, found, _ := f.users.GetByID(context.Background(), tok.UserID)
	if !found {
		return tok, nil, nil, nil
	}
	n, found, _ := f.tenants.GetByID(context.Background(), u.TenantID)
	if !found {
		return tok, u, nil, nil
	}
	return tok, u, n, nil
}

func (f *fakeTokens) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, id)
	return nil
}

// --- repos ---

type fakeRepos struct {
	mu   sync.Mutex
	data map[string]tenancy.Repo
	seq  int
}

func newFakeRepos() *fakeRepos { return &fakeRepos{data: map[string]tenancy.Repo{}} }

func (f *fakeRepos) Create(_ context.Context, repo tenancy.Repo) (*tenancy.Repo, error) {
	if repo.TenantID == "" || repo.Path == "" || repo.Upstream == "" {
		return nil, errValidation("repo fields are required")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if repo.ID == "" {
		f.seq++
		repo.ID = idf("repo", f.seq)
	}
	repo.CreatedAt = time.Now()
	f.data[repo.ID] = repo
	out := repo
	return &out, nil
}

func (f *fakeRepos) GetByID(_ context.Context, id string) (*tenancy.Repo, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	repo, ok := f.data[id]
	if !ok {
		return nil, false, nil
	}
	out := repo
	return &out, true, nil
}

func (f *fakeRepos) ListByTenant(_ context.Context, tenantID string) ([]tenancy.Repo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tenancy.Repo
	for _, repo := range f.data {
		if repo.TenantID == tenantID {
			out = append(out, repo)
		}
	}
	return out, nil
}

// Update mutates the editable fields (upstream, auth type, credential) by id,
// leaving path/tenant/created_at intact — mirroring the real RepoRepo.Update
// where the path is immutable on edit.
func (f *fakeRepos) Update(_ context.Context, repo tenancy.Repo) (*tenancy.Repo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	existing, ok := f.data[repo.ID]
	if !ok {
		return nil, errValidation("repo not found")
	}
	if repo.UpstreamAuthType == "" {
		repo.UpstreamAuthType = string(tenancy.UpstreamAuthPublic)
	}
	existing.Upstream = repo.Upstream
	existing.UpstreamAuthType = repo.UpstreamAuthType
	existing.UpstreamCredential = repo.UpstreamCredential
	f.data[repo.ID] = existing
	out := existing
	return &out, nil
}

func (f *fakeRepos) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, id)
	return nil
}

// --- grants ---

type fakeGrants struct {
	mu   sync.Mutex
	data map[string]tenancy.Grant
	seq  int
	// repos is the backing repo fake. ListByTenant has no tenant column on
	// grants, so it joins through repos exactly like the real GrantRepo
	// (SELECT ... FROM grants g JOIN repos rp WHERE rp.tenant_id = $1). It is
	// wired by newTestEnv so the tenant-wide grant matrix can be exercised
	// hermetically without a database.
	repos *fakeRepos
}

func newFakeGrants() *fakeGrants { return &fakeGrants{data: map[string]tenancy.Grant{}} }

func (f *fakeGrants) Create(_ context.Context, g tenancy.Grant) (*tenancy.Grant, error) {
	if g.UserID == "" || g.RepoID == "" {
		return nil, errValidation("grant user_id/repo_id is required")
	}
	if !g.Permission.Valid() {
		return nil, errValidation("invalid permission")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if g.ID == "" {
		f.seq++
		g.ID = idf("grant", f.seq)
	}
	g.CreatedAt = time.Now()
	f.data[g.ID] = g
	out := g
	return &out, nil
}

func (f *fakeGrants) ListByUser(_ context.Context, userID string) ([]tenancy.Grant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tenancy.Grant
	for _, g := range f.data {
		if g.UserID == userID {
			out = append(out, g)
		}
	}
	return out, nil
}

// ListByTenant returns every grant whose repo belongs to tenantID, joining
// through the repo fake (grants carry no tenant column) so a grant on another
// tenant's repo is never returned — the same cross-tenant guarantee the real
// GrantRepo.ListByTenant gets from its JOIN repos / WHERE rp.tenant_id clause.
func (f *fakeGrants) ListByTenant(_ context.Context, tenantID string) ([]tenancy.Grant, error) {
	f.mu.Lock()
	grants := make([]tenancy.Grant, 0, len(f.data))
	for _, g := range f.data {
		grants = append(grants, g)
	}
	f.mu.Unlock()

	var out []tenancy.Grant
	for _, g := range grants {
		repo, found, _ := f.repos.GetByID(context.Background(), g.RepoID)
		if found && repo.TenantID == tenantID {
			out = append(out, g)
		}
	}
	return out, nil
}

// ListByRepo returns every grant on repoID.
func (f *fakeGrants) ListByRepo(_ context.Context, repoID string) ([]tenancy.Grant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tenancy.Grant
	for _, g := range f.data {
		if g.RepoID == repoID {
			out = append(out, g)
		}
	}
	return out, nil
}

func (f *fakeGrants) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, id)
	return nil
}

// --- memberships (satisfies MembershipService) ---

// fakeMemberships is an in-memory MembershipService: it maps a userID to that
// user's memberships ([]TenantMembership, ordered by slug — the caller seeds them
// in slug order), and derives GetRole / ListUsersForTenant / Add / Remove from the
// same map. It mirrors the real *tenancy.MembershipRepo shape (ListTenantsForUser
// ordered by slug; GetRole returning ("",false,nil) for a non-membership;
// ListUsersForTenant returning each member with its PER-MEMBERSHIP role and the
// identity fields from the shared user fake; Add as an UPSERT defaulting role to
// "member"; Remove deleting exactly one pair idempotently). The userID-keyed map
// answers BOTH directions: ListTenantsForUser/GetRole index by userID, and
// ListUsersForTenant scans every membership for ones in the target tenant. Wired
// to the shared user fake by newTestEnv so ListUsersForTenant's identity fields
// (email/tenant_id/status/created_at) stay consistent with the user store; nil-safe
// (degrades to an empty identity when unset). Map-backed and mutex-guarded so the
// /me + switch + member-management tests run hermetically with no database.
type fakeMemberships struct {
	mu sync.Mutex
	// data maps userID -> the user's memberships (each carries tenant id/slug/name
	// + the per-membership role). The caller seeds these in the order they want
	// returned (the real repo orders by slug).
	data map[string][]tenancy.TenantMembership
	// users backs ListUsersForTenant's identity join (user_tenants ⋈ users),
	// mirroring the real repo. Wired by newTestEnv; nil-safe.
	users *fakeUsers
}

func newFakeMemberships() *fakeMemberships {
	return &fakeMemberships{data: map[string][]tenancy.TenantMembership{}}
}

// add registers (or appends) a membership for userID. Callers seed in slug order
// to mirror the real ListTenantsForUser ORDER BY slug.
func (f *fakeMemberships) add(userID string, m tenancy.TenantMembership) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[userID] = append(f.data[userID], m)
}

// setRole upserts the per-membership role for (userID, tenantID) in place,
// preserving the seeded tenant id/slug/name. It is the test-side mirror of a
// role change reaching the membership plane (the real repo's Add UPSERT). Tests
// that promote/demote a member via the legacy Users.SetRole use this to keep the
// membership role — the source of truth for the membership-based admin-count — in
// sync. When no membership exists yet it appends one carrying only the role +
// tenant id (slug/name left empty, which the admin-count/member-list paths do not
// read).
func (f *fakeMemberships) setRole(userID, tenantID, role string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ms := f.data[userID]
	for i := range ms {
		if ms[i].TenantID == tenantID {
			ms[i].Role = role
			f.data[userID] = ms
			return
		}
	}
	f.data[userID] = append(ms, tenancy.TenantMembership{TenantID: tenantID, Role: role})
}

func (f *fakeMemberships) ListTenantsForUser(_ context.Context, userID string) ([]tenancy.TenantMembership, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.data[userID]
	out := make([]tenancy.TenantMembership, len(src))
	copy(out, src)
	return out, nil
}

func (f *fakeMemberships) GetRole(_ context.Context, userID, tenantID string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.data[userID] {
		if m.TenantID == tenantID {
			return m.Role, true, nil
		}
	}
	return "", false, nil
}

// ListUsersForTenant scans every user's memberships for ones in tenantID and
// returns each member as a tenancy.User whose Role is the PER-MEMBERSHIP role
// (mirroring the real repo's return-shape contract) and whose identity fields come
// from the shared user fake, so identity stays consistent across the test env. A
// membership whose user is absent from the user fake is skipped (a dangling
// membership cannot appear as a phantom member). Order is not guaranteed (the map
// scan is unordered) — callers index by id, matching the real repo's
// ORDER BY created_at not being relied upon by the member-list/count consumers.
func (f *fakeMemberships) ListUsersForTenant(_ context.Context, tenantID string) ([]tenancy.User, error) {
	f.mu.Lock()
	type member struct {
		userID string
		role   string
	}
	var hits []member
	for userID, ms := range f.data {
		for _, m := range ms {
			if m.TenantID == tenantID {
				hits = append(hits, member{userID: userID, role: m.Role})
			}
		}
	}
	f.mu.Unlock()

	out := make([]tenancy.User, 0, len(hits))
	for _, h := range hits {
		if f.users == nil {
			// No identity join wired: surface a minimal user carrying only the id +
			// membership role (defensive, mirrors FindByHash's nil-safe degrade).
			out = append(out, tenancy.User{ID: h.userID, TenantID: tenantID, Role: h.role})
			continue
		}
		u, found, _ := f.users.GetByID(context.Background(), h.userID)
		if !found {
			continue
		}
		cp := *u
		cp.Role = h.role // RETURN-SHAPE CONTRACT: the membership role, not users.role.
		out = append(out, cp)
	}
	return out, nil
}

// Add upserts the membership for (m.UserID, m.TenantID), defaulting an empty role
// to "member" — mirroring the real MembershipRepo.Add (ON CONFLICT DO UPDATE role).
// Re-adding an existing pair updates its role; a new pair is appended. The
// returned Membership carries the resolved role. The fake does not enrich the
// stored TenantMembership's slug/name on a brand-new pair (the member-list/count
// paths read identity from the user fake, not these fields).
func (f *fakeMemberships) Add(_ context.Context, m tenancy.Membership) (*tenancy.Membership, error) {
	if m.UserID == "" || m.TenantID == "" {
		return nil, errValidation("membership user_id/tenant_id is required")
	}
	if m.Role == "" {
		m.Role = "member"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ms := f.data[m.UserID]
	for i := range ms {
		if ms[i].TenantID == m.TenantID {
			ms[i].Role = m.Role // upsert: update role on conflict.
			f.data[m.UserID] = ms
			out := m
			return &out, nil
		}
	}
	f.data[m.UserID] = append(ms, tenancy.TenantMembership{TenantID: m.TenantID, Role: m.Role})
	out := m
	return &out, nil
}

// Remove deletes exactly the (userID, tenantID) membership, leaving the user's
// other memberships intact. A missing pair is a no-op (idempotent), mirroring the
// real MembershipRepo.Remove DELETE-affecting-zero-rows shape.
func (f *fakeMemberships) Remove(_ context.Context, userID, tenantID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	ms := f.data[userID]
	out := ms[:0]
	for _, m := range ms {
		if m.TenantID == tenantID {
			continue
		}
		out = append(out, m)
	}
	f.data[userID] = out
	return nil
}

// --- fake auth resolver (satisfies auth.TokenResolver) ---

// fakeResolver implements auth.TokenResolver against the in-memory token/user/
// tenant fakes, so the package's wiring of auth.Middleware is exercised end to
// end without a database.
type fakeResolver struct {
	tokens  *fakeTokens
	users   *fakeUsers
	tenants *fakeTenants
}

func (f *fakeResolver) FindByHash(_ context.Context, hash string) (*tenancy.Token, *tenancy.User, *tenancy.Tenant, error) {
	f.tokens.mu.Lock()
	var tok *tenancy.Token
	for _, t := range f.tokens.data {
		if t.TokenHash == hash {
			cp := t
			tok = &cp
			break
		}
	}
	f.tokens.mu.Unlock()
	if tok == nil {
		return nil, nil, nil, nil
	}
	u, found, _ := f.users.GetByID(context.Background(), tok.UserID)
	if !found {
		return nil, nil, nil, nil
	}
	n, found, _ := f.tenants.GetByID(context.Background(), u.TenantID)
	if !found {
		return nil, nil, nil, nil
	}
	return tok, u, n, nil
}

func (f *fakeResolver) TouchLastUsed(_ context.Context, _ string, _ time.Time) error { return nil }

// errValidation mimics a tenancy validation error so statusForError maps it to
// 400 (it matches on the "is required"/"invalid permission" substrings).
func errValidation(msg string) error { return &validationErr{msg: "tenancy: " + msg} }

type validationErr struct{ msg string }

func (e *validationErr) Error() string { return e.msg }

// idf builds a deterministic fake UUID-ish id for tests.
func idf(prefix string, n int) string {
	const digits = "0123456789"
	return prefix + "-" + string(digits[n%10]) + string(digits[(n/10)%10])
}
