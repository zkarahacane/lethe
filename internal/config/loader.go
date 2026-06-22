package config

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zkarahacane/lethe/internal/engine"
)

// engineStore is a local alias for engine.Store to keep the import explicit
// at the loader boundary without redefining the interface.
type engineStore = engine.Store

// LoadAndInject reads the layered configuration from configDir, validates it,
// and injects forced overrides into the supplied store under the bijection
// invariant.
//
// Layout under configDir:
//
//	global.yaml          (optional — missing OK, defaults to zero GlobalConfig)
//	repos.yaml           (REQUIRED — missing → error)
//	repos/<slug>.yaml    (optional per-repo overlays; slug = path with "/" → "-")
//
// Forced overrides from global.yaml and each overlay are written to store
// via store.Put(real, fake, guessCategory(real)). Bijection violations abort
// startup so the gateway never serves traffic with a contradictory mapping.
//
// D-03 (layered config): global is merged first; per-repo overlays merge on
// top. The returned Config carries Overlays keyed by repo path so Phase 3 can
// look up per-repo patterns at request time.
//
// DET-05 deferral: PatternConfig fields (AllowlistAdditions etc.) are
// parsed and persisted into the returned Config but NOT wired into the
// running engine in this phase. Phase 3 consumes them at gateway boot.
//
// T-02-02 mitigation: every RepoEntry.Upstream is validated via
// validateUpstreamURL before any override is injected; non-https schemes
// abort startup.
func LoadAndInject(configDir string, store engineStore) (*Config, error) {
	global, err := loadGlobal(filepath.Join(configDir, "global.yaml"))
	if err != nil {
		return nil, err
	}

	repos, err := loadRepos(filepath.Join(configDir, "repos.yaml"))
	if err != nil {
		return nil, fmt.Errorf("config: repos.yaml required: %w", err)
	}

	// Validate upstream URLs (T-02-02 SSRF mitigation) and detect duplicate paths.
	//
	// D-04 (Phase 3) — the routing layer treats `foo` and `foo.git` as
	// equivalent inbound paths via the `.git` suffix tolerance. Allowing
	// both in repos.yaml would make routing non-deterministic, so the
	// loader rejects the pair here at startup with the same severity as
	// a literal duplicate-path collision. The check fires inside this
	// loop (BEFORE injectOverrides runs at the end of LoadAndInject) so
	// a malformed repos.yaml can never partially mutate the mapping
	// store. Path prefix matters: `org/foo` and `team/foo.git` do NOT
	// collide because they would route differently.
	seen := make(map[string]bool, len(repos.Repos))
	for _, entry := range repos.Repos {
		if entry.Path == "" {
			return nil, fmt.Errorf("config: repo entry has empty path")
		}
		if entry.Upstream == "" {
			return nil, fmt.Errorf("config: repo %q: empty upstream", entry.Path)
		}
		if err := validateUpstreamURL(entry.Upstream); err != nil {
			return nil, fmt.Errorf("config: repo %q: %w", entry.Path, err)
		}
		if seen[entry.Path] {
			return nil, fmt.Errorf("config: duplicate path %q in repos.yaml", entry.Path)
		}
		// D-04 ambiguity check — symmetric on both orderings via the
		// shared `seen` map.
		if strings.HasSuffix(entry.Path, ".git") {
			trimmed := strings.TrimSuffix(entry.Path, ".git")
			if trimmed != "" && seen[trimmed] {
				return nil, fmt.Errorf("config: ambiguous paths %q and %q in repos.yaml (.git suffix tolerance would make routing ambiguous)", trimmed, entry.Path)
			}
		} else if seen[entry.Path+".git"] {
			return nil, fmt.Errorf("config: ambiguous paths %q and %q in repos.yaml (.git suffix tolerance would make routing ambiguous)", entry.Path, entry.Path+".git")
		}
		seen[entry.Path] = true
	}

	// Load per-repo overlays. Missing overlay file is NOT an error.
	overlays := make(map[string]RepoOverlay, len(repos.Repos))
	for _, entry := range repos.Repos {
		slug := strings.ReplaceAll(entry.Path, "/", "-")
		overlayPath := filepath.Join(configDir, "repos", slug+".yaml")
		ov, err := loadOverlay(overlayPath)
		if err != nil {
			return nil, fmt.Errorf("config: overlay %q: %w", slug, err)
		}
		if ov != nil {
			overlays[entry.Path] = *ov
		}
	}

	// Inject forced overrides. Global first, then each overlay in
	// deterministic (sorted) order so startup is repeatable across runs.
	if err := injectOverrides(global.Overrides, store); err != nil {
		return nil, err
	}
	overlayPaths := make([]string, 0, len(overlays))
	for p := range overlays {
		overlayPaths = append(overlayPaths, p)
	}
	sort.Strings(overlayPaths)
	for _, p := range overlayPaths {
		if err := injectOverrides(overlays[p].Overrides, store); err != nil {
			return nil, err
		}
	}

	return &Config{
		Global:   *global,
		Repos:    *repos,
		Overlays: overlays,
	}, nil
}

// injectOverrides iterates a real→fake map in sorted key order and Puts each
// pair into the store via guessCategory. Bijection violations are wrapped
// with the offending pair for operator diagnosis.
func injectOverrides(overrides map[string]string, store engineStore) error {
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, real := range keys {
		fake := overrides[real]
		if err := store.Put(real, fake, guessCategory(real)); err != nil {
			if strings.Contains(err.Error(), "bijection violation") {
				return fmt.Errorf("config: override %q→%q: bijection violation: %w", real, fake, err)
			}
			return fmt.Errorf("config: override %q→%q: %w", real, fake, err)
		}
	}
	return nil
}

// validateUpstreamURL closes T-02-02. Phase 2 supports https:// only;
// file://, git://, ssh:// and anything else aborts startup.
func validateUpstreamURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("config: empty upstream")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("config: parse upstream %q: %w", raw, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("config: upstream %q: unsupported scheme %q (only https supported in Phase 2)", raw, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("config: upstream %q: missing host", raw)
	}
	return nil
}

// gitVersionRE captures the leading semver triple from `git version X.Y.Z[...]`.
var gitVersionRE = regexp.MustCompile(`^git version (\d+)\.(\d+)(?:\.(\d+))?`)

// RequireGitVersion runs `git version` and aborts startup if the binary is
// missing or older than minVersion (e.g. "2.35.0", the general fast-export
// pipeline baseline). NOTE: --signed-commits=strip actually requires git >=
// 2.50.0; it is NOT gated here — that flag is applied CONDITIONALLY at the
// pipeline layer (internal/pipeline.signedCommitsSupported), so this startup
// floor deliberately stays at 2.35.0 to keep the alpine 3.21 runtime
// (git 2.47.3) supported.
func RequireGitVersion(ctx context.Context, minVersion string) error {
	out, err := exec.CommandContext(ctx, "git", "version").Output()
	if err != nil {
		return fmt.Errorf("config: git binary required: %w", err)
	}
	m := gitVersionRE.FindStringSubmatch(strings.TrimSpace(string(out)))
	if m == nil {
		return fmt.Errorf("config: cannot parse git version from %q", string(out))
	}
	patch := "0"
	if m[3] != "" {
		patch = m[3]
	}
	got := fmt.Sprintf("%s.%s.%s", m[1], m[2], patch)
	if cmpVersion(got, minVersion) < 0 {
		return fmt.Errorf("config: git version %s below required %s", got, minVersion)
	}
	return nil
}

// cmpVersion returns -1/0/1 by comparing dot-separated numeric components.
// Non-numeric or missing components are treated as 0 (fail-safe — never panics).
func cmpVersion(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		ai := 0
		bi := 0
		if i < len(as) {
			ai, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			bi, _ = strconv.Atoi(bs[i])
		}
		if ai < bi {
			return -1
		}
		if ai > bi {
			return 1
		}
	}
	return 0
}

// loadGlobal reads <path> as a GlobalConfig. Missing file is NOT an error —
// it returns a zero-valued GlobalConfig so global.yaml is optional.
func loadGlobal(path string) (*GlobalConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &GlobalConfig{}, nil
		}
		return nil, fmt.Errorf("config: read global: %w", err)
	}
	var cfg GlobalConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config: parse global: %w", err)
	}
	return &cfg, nil
}

// loadRepos reads <path> as a ReposConfig. Missing file IS an error — an
// empty allowlist would refuse all inbound paths, which is rarely what an
// operator wants and is harder to diagnose than a clear "required" error.
func loadRepos(path string) (*ReposConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read repos: %w", err)
	}
	var cfg ReposConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config: parse repos: %w", err)
	}
	return &cfg, nil
}

// loadOverlay reads <path> as a RepoOverlay. Missing file is NOT an error —
// overlays are optional per-repo customization. Returns (nil, nil) when the
// file does not exist so callers can distinguish "no overlay" from
// "empty overlay".
func loadOverlay(path string) (*RepoOverlay, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("config: read overlay: %w", err)
	}
	var ov RepoOverlay
	if err := yaml.Unmarshal(data, &ov); err != nil {
		return nil, fmt.Errorf("config: parse overlay: %w", err)
	}
	return &ov, nil
}

// guessCategory is a best-effort heuristic that classifies a real value into
// one of the four engine categories so the forced-override Put lands in the
// correct bucket. Operators can be explicit by following the established
// pattern format. Never panics — falls back to CategoryHostname for
// ambiguous inputs.
var (
	ipv4RE      = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)
	namespaceRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*-(prod|staging|dev|qa|uat|test|preprod)$`)
)

var internalTLDs = []string{".internal", ".local", ".corp", ".lan", ".priv"}

func guessCategory(real string) engine.Category {
	if ipv4RE.MatchString(real) {
		return engine.CategoryIPv4
	}
	if strings.Contains(real, ".") {
		for _, tld := range internalTLDs {
			if strings.HasSuffix(real, tld) {
				return engine.CategoryFQDN
			}
		}
	}
	if namespaceRE.MatchString(real) {
		return engine.CategoryNamespace
	}
	return engine.CategoryHostname
}
