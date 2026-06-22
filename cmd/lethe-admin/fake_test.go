package main

import (
	"context"
	"sync"
	"time"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// fakeStores is an in-memory implementation of every consumer interface the
// subcommands depend on. It mirrors the real *tenancy.*Repo semantics: Create
// takes the domain struct (id/role/scopes defaulted), single-row getters return
// (*T, found, nil), and Delete of an absent id is a no-op (nil error), exactly
// like the SQL DELETE affecting zero rows. This lets the bulk of the suite run
// with no Docker.
type fakeStores struct {
	mu sync.Mutex

	tenants     []tenancy.Tenant
	users       []tenancy.User
	tokens      []tenancy.Token
	repos       []tenancy.Repo
	grants      []tenancy.Grant
	memberships []tenancy.Membership

	// passwordHashes records the argon2id PHC hash SetPasswordHash persisted per
	// user id, mirroring the real users.password_hash column. A user id absent
	// from the map has NULL password_hash (no local password set) — exactly the
	// no-password create path. The raw password is NEVER stored here (only the
	// hash) so a test can assert the plaintext never reaches persistence.
	passwordHashes map[string]string

	// revokedSessions counts how many times RevokeAllForUser was called per user
	// id, mirroring the credential-rotation that `user create --password` performs
	// (CR-02). A test asserts a password set revokes the user's existing sessions.
	revokedSessions map[string]int

	// seq counts per id-prefix so each entity kind has its own 1-based
	// sequence (ten-1, repo-1, tok-1, …). A single shared counter would make
	// the first repo created after a tenant come out as repo-2, which is
	// surprising in assertions; the real DB uses independent UUIDs, so
	// per-prefix is the closest readable analog.
	seq map[string]int
}

func newFakeStores() *fakeStores {
	return &fakeStores{seq: map[string]int{}, passwordHashes: map[string]string{}, revokedSessions: map[string]int{}}
}

func (f *fakeStores) nextID(prefix string) string {
	f.seq[prefix]++
	return prefix + "-" + itoa(f.seq[prefix])
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// fixedTime is a deterministic clock for tests.
var fixedTime = time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)

// deps returns a *deps wired to this fake with deterministic token generation
// and clock.
func (f *fakeStores) deps() *deps {
	return &deps{
		tenants:     tenantFake{f},
		users:       userFake{f},
		tokens:      tokenFake{f},
		repos:       repoFake{f},
		grants:      grantFake{f},
		sessions:    sessionFake{f},
		memberships: membershipFake{f},
		genToken:    func() (string, error) { return "lethe_pat_RAWSECRET", nil },
		hashToken:   func(raw string) string { return "HASH(" + raw + ")" },
		now:         func() time.Time { return fixedTime },
	}
}

// install wires this fake as the package-level openDeps and returns a restore
// func.
func (f *fakeStores) install() func() {
	prev := openDeps
	openDeps = func(ctx context.Context) (*deps, func(), error) {
		return f.deps(), func() {}, nil
	}
	return func() { openDeps = prev }
}

// --- tenant ---

type tenantFake struct{ f *fakeStores }

func (t tenantFake) Create(ctx context.Context, ten tenancy.Tenant) (*tenancy.Tenant, error) {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	if ten.ID == "" {
		ten.ID = t.f.nextID("ten")
	}
	ten.CreatedAt = fixedTime
	t.f.tenants = append(t.f.tenants, ten)
	return &ten, nil
}

func (t tenantFake) GetBySlug(ctx context.Context, slug string) (*tenancy.Tenant, bool, error) {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	for i := range t.f.tenants {
		if t.f.tenants[i].Slug == slug {
			cp := t.f.tenants[i]
			return &cp, true, nil
		}
	}
	return nil, false, nil
}

func (t tenantFake) GetByID(ctx context.Context, id string) (*tenancy.Tenant, bool, error) {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	for i := range t.f.tenants {
		if t.f.tenants[i].ID == id {
			cp := t.f.tenants[i]
			return &cp, true, nil
		}
	}
	return nil, false, nil
}

func (t tenantFake) List(ctx context.Context) ([]tenancy.Tenant, error) {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	out := make([]tenancy.Tenant, len(t.f.tenants))
	copy(out, t.f.tenants)
	return out, nil
}

func (t tenantFake) Delete(ctx context.Context, id string) error {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	for i := range t.f.tenants {
		if t.f.tenants[i].ID == id {
			t.f.tenants = append(t.f.tenants[:i], t.f.tenants[i+1:]...)
			break
		}
	}
	return nil
}

// --- user ---

type userFake struct{ f *fakeStores }

func (u userFake) Create(ctx context.Context, us tenancy.User) (*tenancy.User, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	if us.ID == "" {
		us.ID = u.f.nextID("usr")
	}
	if us.Role == "" {
		us.Role = "member"
	}
	us.CreatedAt = fixedTime
	u.f.users = append(u.f.users, us)
	return &us, nil
}

func (u userFake) ListByTenant(ctx context.Context, tenantID string) ([]tenancy.User, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	var out []tenancy.User
	for i := range u.f.users {
		if u.f.users[i].TenantID == tenantID {
			out = append(out, u.f.users[i])
		}
	}
	return out, nil
}

// SetPasswordHash records the argon2id PHC hash for a user id, mirroring the
// real UserRepo.SetPasswordHash single-column UPDATE. A missing id is a no-op
// (no error), matching the store's UPDATE-affecting-zero-rows shape. It stores
// ONLY the hash — never a raw password.
func (u userFake) SetPasswordHash(ctx context.Context, id, hash string) error {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	u.f.passwordHashes[id] = hash
	return nil
}

// GetByEmailGlobal scans the users slice for a matching email IGNORING tenant,
// mirroring the real UserRepo.GetByEmailGlobal (the global-identity lookup that
// powers known-email attach in MEMBERSHIP-AWARE `user create`). It returns
// (*user, true, nil) for a match and (nil, false, nil) when absent — the
// (*T, found, nil) not-found contract the rest of the fakes use. Because the
// migration-0009 collision guard makes an email map to at most one users row, the
// first match is unambiguous.
func (u userFake) GetByEmailGlobal(ctx context.Context, email string) (*tenancy.User, bool, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	for i := range u.f.users {
		if u.f.users[i].Email == email {
			cp := u.f.users[i]
			return &cp, true, nil
		}
	}
	return nil, false, nil
}

// SetDefaultTenant updates the matching user's DefaultTenantID in place,
// mirroring the real UserRepo.SetDefaultTenant single-column UPDATE. A missing id
// is a no-op (no error), matching the store's UPDATE-affecting-zero-rows shape.
func (u userFake) SetDefaultTenant(ctx context.Context, id, tenantID string) error {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	for i := range u.f.users {
		if u.f.users[i].ID == id {
			u.f.users[i].DefaultTenantID = tenantID
			break
		}
	}
	return nil
}

func (u userFake) Delete(ctx context.Context, id string) error {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	for i := range u.f.users {
		if u.f.users[i].ID == id {
			u.f.users = append(u.f.users[:i], u.f.users[i+1:]...)
			break
		}
	}
	return nil
}

// --- token ---

type tokenFake struct{ f *fakeStores }

func (tk tokenFake) Create(ctx context.Context, t tenancy.Token) (*tenancy.Token, error) {
	tk.f.mu.Lock()
	defer tk.f.mu.Unlock()
	if t.ID == "" {
		t.ID = tk.f.nextID("tok")
	}
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	t.CreatedAt = fixedTime
	tk.f.tokens = append(tk.f.tokens, t)
	return &t, nil
}

func (tk tokenFake) ListByUser(ctx context.Context, userID string) ([]tenancy.Token, error) {
	tk.f.mu.Lock()
	defer tk.f.mu.Unlock()
	var out []tenancy.Token
	for i := range tk.f.tokens {
		if tk.f.tokens[i].UserID == userID {
			out = append(out, tk.f.tokens[i])
		}
	}
	return out, nil
}

func (tk tokenFake) Delete(ctx context.Context, id string) error {
	tk.f.mu.Lock()
	defer tk.f.mu.Unlock()
	for i := range tk.f.tokens {
		if tk.f.tokens[i].ID == id {
			tk.f.tokens = append(tk.f.tokens[:i], tk.f.tokens[i+1:]...)
			break
		}
	}
	return nil
}

// --- repo ---

type repoFake struct{ f *fakeStores }

func (r repoFake) Create(ctx context.Context, rp tenancy.Repo) (*tenancy.Repo, error) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if rp.ID == "" {
		rp.ID = r.f.nextID("repo")
	}
	rp.CreatedAt = fixedTime
	r.f.repos = append(r.f.repos, rp)
	return &rp, nil
}

func (r repoFake) ListByTenant(ctx context.Context, tenantID string) ([]tenancy.Repo, error) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	var out []tenancy.Repo
	for i := range r.f.repos {
		if r.f.repos[i].TenantID == tenantID {
			out = append(out, r.f.repos[i])
		}
	}
	return out, nil
}

func (r repoFake) Delete(ctx context.Context, id string) error {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for i := range r.f.repos {
		if r.f.repos[i].ID == id {
			r.f.repos = append(r.f.repos[:i], r.f.repos[i+1:]...)
			break
		}
	}
	return nil
}

// --- session ---

type sessionFake struct{ f *fakeStores }

// RevokeAllForUser records the per-user revocation count, mirroring the real
// SessionRepo.RevokeAllForUser UPDATE. It returns a 0 rows-affected count (the
// fake stores no live sessions) but the call itself is what the CR-02 test
// asserts happened.
func (s sessionFake) RevokeAllForUser(ctx context.Context, userID string) (int64, error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.revokedSessions[userID]++
	return 0, nil
}

// --- membership ---

type membershipFake struct{ f *fakeStores }

// Add UPSERTs a (user, tenant) membership into the slice, mirroring the real
// MembershipRepo.Add: the role defaults to "member" when empty, and re-adding an
// existing (user, tenant) pair UPDATES its role rather than appending a duplicate
// (the composite-PK UPSERT semantics). CreatedAt is stamped on first insert and
// preserved on a re-add (only role changes), matching the RETURNING contract.
func (m membershipFake) Add(ctx context.Context, mem tenancy.Membership) (*tenancy.Membership, error) {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	if mem.Role == "" {
		mem.Role = "member"
	}
	for i := range m.f.memberships {
		if m.f.memberships[i].UserID == mem.UserID && m.f.memberships[i].TenantID == mem.TenantID {
			m.f.memberships[i].Role = mem.Role // UPSERT: update role, keep created_at
			cp := m.f.memberships[i]
			return &cp, nil
		}
	}
	mem.CreatedAt = fixedTime
	m.f.memberships = append(m.f.memberships, mem)
	cp := mem
	return &cp, nil
}

// --- grant ---

type grantFake struct{ f *fakeStores }

func (g grantFake) Create(ctx context.Context, gr tenancy.Grant) (*tenancy.Grant, error) {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()
	if gr.ID == "" {
		gr.ID = g.f.nextID("grant")
	}
	gr.CreatedAt = fixedTime
	g.f.grants = append(g.f.grants, gr)
	return &gr, nil
}

func (g grantFake) ListByUser(ctx context.Context, userID string) ([]tenancy.Grant, error) {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()
	var out []tenancy.Grant
	for i := range g.f.grants {
		if g.f.grants[i].UserID == userID {
			out = append(out, g.f.grants[i])
		}
	}
	return out, nil
}

func (g grantFake) Delete(ctx context.Context, id string) error {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()
	for i := range g.f.grants {
		if g.f.grants[i].ID == id {
			g.f.grants = append(g.f.grants[:i], g.f.grants[i+1:]...)
			break
		}
	}
	return nil
}
