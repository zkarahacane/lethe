// Package inspect — gazetteer.go
//
// Phase-25 PRECISION noise gazetteer: the deterministic, license-clean
// stoplists that let the review queue drop generic ecosystem noise (SPIKE-3 §4
// measured the visible top-STRIP queue at 81% generic noise on code/manifest
// heavy stacks). This file ships ONLY DATA — three read-only, package-level
// sets built at init, in the same idiom as ecosystemAllow (lexicon.go),
// codeNoiseRoots (codeextract.go) and knownAptPackageRoots (precision.go). The
// Wave-2 hook (filterOccurrences) is what consumes these tables; nothing here
// changes detector behavior.
//
// # Why hardcoded Go maps, not //go:embed (decision D-01)
//
// Every existing noise/allow table in this package is a package-level var or a
// func()map{...}() literal evaluated at init; the package ships ZERO embeds. The
// curated short-name lists are small (a CURATED stoplist of the high-frequency
// noise roots SPIKE-3 named — NOT a full PyPI/npm/Maven/registry mirror — the
// SPEC boundary), so an embed buys nothing and breaks the established
// read-only-map-at-init pattern. If these lists ever grow to thousands of
// entries the embed decision is a one-file refactor (see CONTEXT D-01).
//
// # License provenance (decision D-02 / REQ-25-3, hard gate)
//
// Every datum here is either a trivially-public ecosystem fact (a language
// stdlib module name, a protocol abbreviation, a file-extension token) or a
// curated entry sourced from WikiSER (Apache-2.0) or the CNCF Landscape
// (Apache-2.0). NO entry derives from a share-alike registry — those would block
// the open-core path. The co-located NOTICE file documents per-dataset
// provenance + SPDX, and gazetteer_test.go runs the REQ-25-3 license grep-gate
// over this source + NOTICE.
//
// # Determinism / no-dependency discipline (REQ-25-8)
//
//   - The three sets are read-only package-level vars built once at init via the
//     shared lexiconSet helper (lowercases each entry); they are never mutated
//     and no exported behavior depends on map-iteration order.
//   - NO new dependency: data only, stdlib-only path, CGO_ENABLED=0 clean.
//
// # Recall-safety guard (decision D-12)
//
// The stoplists contain ONLY genuine ecosystem short-names — NEVER a bare
// org-acronym shape. The phase-24 structured-naming detector surfaces bare
// acronyms that are absent from every set here, so they pass the Wave-2 filter
// untouched and recall is preserved. The synthetic-org-token guard lives in
// gazetteer_test.go::TestGazetteer_NoOrgTokenForceKept, which asserts that the
// planted synthetic identifiers are absent from all three sets.
package inspect

import "strings"

// packageNoiseRoots — high-frequency language / SDK package & module SHORT-NAMES
// that dominate the STRIP queue when code mode harvests import/package/manifest
// tokens (SPIKE-3 §4 class 1: "import"/"package" is the single largest candidate
// type on every code repo — 98% noise on code-poly stacks). A token matched here
// is ecosystem noise, never an org fingerprint, and is consumed as a whole-value
// KEEP root in Wave 2.
//
// This is a CURATED short-name stoplist of the noise roots SPIKE-3 named plus the
// highest-frequency stdlib/registry siblings — NOT a full registry mirror (SPEC
// out-of-scope: "curated short-name lists, not a full PyPI/npm/Maven index").
// Seeded conservatively: every entry is a genuine, well-known ecosystem name; no
// bare org-acronym shape appears (D-12 guard, enforced by gazetteer_test.go).
//
// Provenance: stdlib module names are public language facts; registry short-names
// are curated from WikiSER (Apache-2.0) + CNCF Landscape (Apache-2.0). See NOTICE.
var packageNoiseRoots = lexiconSet([]string{
	// --- the SPIKE-3 §4 class-1 noise roots (acceptance set, MUST be present) ---
	"shutil", "glob", "pprint", // Python stdlib short-names
	"nltk", "tqdm", "boto3", // PyPI high-frequency
	"lombok", "slf4j", // Maven high-frequency
	"swc", "tsc", "xterm", // npm / toolchain
	"golang", "gopkg", // Go module path roots

	// --- Go stdlib / module roots (public language facts) ---
	"bufio", "bytes", "context", "crypto", "encoding", "errors", "flag",
	"hash", "heap", "ioutil", "json", "list", "math", "mime", "rand",
	"reflect", "ring", "rune", "scanner", "signal", "slices", "sort",
	"strconv", "strings", "sync", "syscall", "template", "unicode", "unsafe",
	"goroutine", "godoc", "gofmt", "govet", "gomod", "gosum",

	// --- Python stdlib / PyPI high-frequency short-names ---
	"argparse", "asyncio", "collections", "csv", "ctypes", "dataclasses",
	"datetime", "decimal", "functools", "hashlib", "importlib", "itertools",
	"logging", "multiprocessing", "pathlib", "pickle", "platform", "queue",
	"sqlite3", "subprocess", "tempfile", "textwrap", "threading", "traceback",
	"typing", "urllib", "venv", "warnings",
	"numpy", "pandas", "scipy", "sklearn", "matplotlib", "seaborn",
	"pytorch", "torch", "torchvision", "tensorflow", "keras", "transformers",
	"pydantic", "sqlalchemy", "alembic", "fastapi", "uvicorn", "gunicorn",
	"celery", "pytest", "tox", "mypy", "ruff", "flake8", "isort", "poetry",
	"pip", "setuptools", "wheel", "pipenv", "virtualenv", "click", "rich",
	"httpx", "aiohttp", "starlette", "jinja2", "werkzeug", "marshmallow",
	"boto", "botocore", "awscli",

	// --- npm / JS / TS ecosystem short-names ---
	"npm", "yarn", "pnpm", "esbuild", "rollup", "babel", "turbopack",
	"prettier", "vitest", "playwright", "cypress", "storybook", "nodemon",
	"ts-node", "tsx", "tslib", "zod", "yup", "dayjs", "luxon", "uuid",
	"chalk", "commander", "yargs", "inquirer", "dotenv", "winston", "pino",
	"redux", "zustand", "mobx", "preact", "svelte", "solid", "remix", "nuxt",
	"vitepress", "astro", "prisma", "drizzle", "knex", "sequelize", "mongoose",
	"socketio", "graphql", "apollo", "trpc", "swr", "tanstack",
	"ansi", "glob", "minimatch", "chokidar", "rimraf",

	// --- Maven / Java / Kotlin / JVM ecosystem short-names ---
	"junit", "mockito", "assertj", "hamcrest", "testng", "jackson", "gson",
	"guava", "okhttp", "retrofit", "logback", "log4j", "log4j2", "jakarta",
	"hibernate", "jooq", "flyway", "liquibase", "micrometer", "resilience4j",
	"mapstruct", "immutables", "auto", "dagger", "jdbi", "caffeine", "rxjava",
	"reactor", "vertx", "quarkus", "micronaut", "ktor", "exposed", "kotlinx",
	"coroutines", "gradle", "maven", "spotless", "checkstyle", "jacoco",

	// --- generic build / toolchain short-names ---
	"make", "cmake", "bazel", "ninja", "clang", "llvm", "gcc", "rustc",
	"cargo", "rustup", "clippy", "serde", "tokio", "hyper", "reqwest", "anyhow",
	"thiserror", "rayon", "actix", "axum", "rocket", "diesel", "sqlx",
})

// protocolAbbrevRoots — protocol, transport and certificate/auth ABBREVIATIONS
// that enter the review queue as bare candidates (SPIKE-3 §4 class 3). These are
// universal, public, never org-specific. A whole-value match is consumed as a
// KEEP root in Wave 2.
//
// MUST contain the SPIKE-3 §4 acceptance set: amqp, mqtt, mtls, cors, ssl, snmp,
// dns. Broadened with the common siblings (tls/http/grpc/...). These are public
// abbreviations; provenance is "public protocol fact" (see NOTICE). NOTE: this is
// a SEPARATE set from knownAptPackageRoots (precision.go) which independently
// lists "ssl" for its apt-`-dev` heuristic — independent membership lookups.
var protocolAbbrevRoots = lexiconSet([]string{
	// --- the SPIKE-3 §4 class-3 acceptance set (MUST be present) ---
	"amqp", "mqtt", "mtls", "cors", "ssl", "snmp", "dns",

	// --- transport / application protocols ---
	"tcp", "udp", "ip", "icmp", "http", "https", "http2", "http3", "quic",
	"grpc", "grpcs", "ws", "wss", "ftp", "sftp", "ftps", "ssh", "scp",
	"smtp", "smtps", "imap", "imaps", "pop3", "ldap", "ldaps", "ntp", "dhcp",
	"sip", "rtp", "rtsp", "stun", "turn", "webrtc", "coap", "stomp", "nats",
	"kafka", "redis", "thrift", "protobuf", "grpcweb", "graphql", "soap",
	"rest", "json", "yaml", "xml", "html", "css", "wsdl", "openapi", "swagger",

	// --- TLS / certificate / auth abbreviations ---
	"tls", "ssl3", "dtls", "pki", "ca", "csr", "crl", "ocsp", "sni", "alpn",
	"hsts", "hmac", "jwt", "jwk", "jwks", "jwe", "jws", "oauth", "oauth2",
	"oidc", "saml", "scim", "spki", "x509", "pem", "der", "pkcs", "rsa",
	"ecdsa", "ed25519", "sha", "sha256", "sha512", "md5", "aes", "gcm",
	"chacha20", "argon2", "bcrypt", "scrypt", "pbkdf2", "totp", "hotp",
	"webauthn", "fido2", "passkey", "acl", "rbac", "abac", "cidr", "vpn",
	"wireguard", "ipsec", "gre", "vxlan", "bgp", "ospf", "vrrp", "lacp",
})

// fileExtFormatRoots — file-extension and data/asset FORMAT tokens that surface
// as bare candidates from filenames and manifests (SPIKE-3 §4 class 2). These are
// universal format identifiers, never org-specific; a whole-value match is a KEEP
// root in Wave 2. This set ALSO carries the SPIKE-3 §4 class-4 public-label roots
// (www/docs/img/sigs/ghcr/semver/httpd) harvested from URLs in prose — they are
// generic infra/doc labels consumed as whole-value KEEP roots in Wave 2.
//
// MUST contain the SPIKE-3 §4 class-2 acceptance set: dll, otf, ttf, jwk, jsonl.
// Some entries (yaml/yml/toml/png/svg/json) may also live in other sets — these
// are independent membership lookups, overlap is harmless. Provenance: public
// file-format / public-label facts (see NOTICE).
var fileExtFormatRoots = lexiconSet([]string{
	// --- the SPIKE-3 §4 class-2 acceptance set (MUST be present) ---
	"dll", "otf", "ttf", "jwk", "jsonl",

	// --- binary / library / object formats ---
	"so", "dylib", "lib", "obj", "exe", "bin", "wasm", "a", "o", "pdb",
	"class", "jar", "war", "ear", "pyc", "pyd", "whl", "egg", "gem", "deb",
	"rpm", "apk", "ipa", "msi", "pkg", "dmg", "img", "iso", "vmdk", "qcow2",

	// --- archive / compression formats ---
	"zip", "gz", "tgz", "bz2", "xz", "zst", "zstd", "lz4", "tar", "7z", "rar",

	// --- data / config / serialization formats ---
	"json", "jsonc", "ndjson", "yaml", "yml", "toml", "ini", "cfg", "conf",
	"env", "properties", "csv", "tsv", "parquet", "avro", "orc", "proto",
	"xml", "xsd", "xsl", "html", "htm", "css", "scss", "sass", "less",
	"md", "mdx", "rst", "adoc", "txt", "log", "lock", "sum", "mod",

	// --- font / image / media formats ---
	"woff", "woff2", "eot", "png", "jpg", "jpeg", "gif", "svg", "webp",
	"ico", "bmp", "tiff", "avif", "mp3", "mp4", "wav", "ogg", "webm", "flac",
	"mov", "mkv", "pdf", "ps", "eps",

	// --- key / cert / token format extensions ---
	"key", "crt", "cer", "pem", "pfx", "p12", "jks", "keystore", "truststore",

	// --- SPIKE-3 §4 class-4 public-domain / URL labels (generic infra/doc) ---
	"www", "docs", "doc", "img", "imgs", "images", "static", "assets", "cdn",
	"sigs", "ghcr", "semver", "httpd", "wiki", "blog", "api", "raw", "registry",
	"download", "downloads", "release", "releases", "mirror", "mirrors", "pkg",
})

// cafAbbrevRoots — Azure Cloud Adoption Framework resource-type ABBREVIATIONS
// (quick-260612-hyz FIX 2c). These are the public Microsoft CAF
// naming-convention abbreviations (learn.microsoft.com, "Abbreviation examples
// for Azure resources") that dominate IaC resource names on Azure stacks
// (rg-*, vnet-*, snet-*, nsg-*, pep-*, ...). They are universal convention
// vocabulary, never org-identifying — a whole-token match is consumed via
// lookupGazetteerSet as a KEEP root so a CAF abbreviation never surfaces as a
// structured-naming org-code candidate.
//
// Overlaps with existing sets (func/log/aks/acr/pip/st) are harmless
// independent lookups — the first matching set wins the reason class.
//
// Provenance: public Microsoft CAF naming-convention facts (see NOTICE). No
// bare org-acronym shape appears (D-12 guard extended in gazetteer_test.go).
var cafAbbrevRoots = lexiconSet([]string{
	"rg", "kv", "vnet", "snet", "nsg", "udr", "pep", "pip", "ampls", "psc",
	"plss", "st", "func", "asp", "appi", "log", "agw", "lb", "aks", "acr",
	"vm", "vmss", "nic", "fw", "bas", "vgw", "lgw", "wan", "mg", "sub",
})

// keywordStoplist — Phase-28 (decision D-03) curated language KEYWORD / BUILTIN
// short-names that surface as bare CategoryTerm candidates when code mode harvests
// package/namespace/import tokens, but which carry NO org fingerprint (a bare
// `string`/`int`/`var`/`class` is a language fact, never an infrastructure
// identifier). A whole-token match is consumed via lookupGazetteerSet as a KEEP
// root in Wave 2 (filterOccurrences::CategoryTerm), so the keyword never
// aggregates, never clusters, never surfaces in the review queue (SUGG-03).
//
// SCOPE BOUNDARY: this is a CURATED, cross-stack stoplist of high-frequency
// keywords/builtins/primitive-type names that recur as bare tokens — NOT a full
// per-language grammar. It deliberately stays small and conservative: every entry
// is a universal language fact, and NO bare org-acronym shape appears (the D-12
// guard, extended in gazetteer_test.go::TestGazetteer_NoOrgTokenForceKept to this
// set). It is built once at init via lexiconSet (lowercased, read-only, no
// mutation) exactly like the Phase-25 sets above.
//
// Provenance: language keywords and primitive-type/builtin names are public,
// trivially-public language facts (Go/Java/C#/Python/JS/TS/Rust/Kotlin/Scala
// grammar). No datum derives from a share-alike or copyleft registry. See NOTICE.
var keywordStoplist = lexiconSet([]string{
	// --- primitive / builtin type names (cross-stack) ---
	"string", "int", "int8", "int16", "int32", "int64", "uint", "uint8",
	"uint16", "uint32", "uint64", "byte", "rune", "bool", "boolean", "char",
	"float", "float32", "float64", "double", "long", "short", "void", "object",
	"number", "bigint", "symbol", "any", "unknown", "never", "decimal", "single",

	// --- universal control-flow / declaration keywords ---
	"if", "else", "for", "while", "do", "switch", "case", "default", "break",
	"continue", "return", "goto", "yield", "await", "async", "throw", "throws",
	"try", "catch", "finally", "var", "let", "const", "val", "func", "function",
	"def", "fn", "lambda", "class", "struct", "interface", "enum", "trait",
	"impl", "type", "typedef", "extends", "implements", "abstract", "override",
	"virtual", "sealed", "partial", "static", "final", "public", "private",
	"protected", "internal", "package", "module", "import", "export", "using",
	"namespace", "new", "delete", "this", "self", "super", "base", "null",
	"nil", "none", "nullptr", "true", "false", "undefined", "void0", "in",
	"is", "as", "of", "from", "with", "where", "select", "and", "or", "not",
	"readonly", "volatile", "synchronized", "transient", "native", "extern",
	"unsafe", "mut", "pub", "use", "mod", "crate", "dyn", "ref", "out", "params",
})

// vendorPrefixAllowlist — Phase-28 (decision D-02) vendor / framework / scope
// PREFIX list. Each entry matches as a PREFIX OF THE FIRST SEGMENT(S) of a dotted
// or scoped import path (microsoft.*, system.*, org.apache.*, @angular/*,
// django.*) — an ecosystem/framework import KEEP signal that is ecosystem-agnostic
// and language-independent.
//
// CRITICAL — this is a PREFIX-OF-FIRST-SEGMENT rule, deliberately DISTINCT from
// the Phase-25 all-segments-known isGazetteerNoise rule (noisekeep.go). It is
// consulted via matchesVendorPrefix, NOT folded into isGazetteerNoise's per-token
// loop, precisely so a proprietary import that merely starts with a generic first
// segment (com.orgcorp.billing — "com" is generic, "orgcorp" is the org tail) is
// NOT auto-kept: the org signal in the tail must survive (recall safety, D-02 /
// T-28A-03). Entries that contain a dot (e.g. "org.apache") are matched as a
// dotted multi-segment prefix; single-token entries match the first segment.
//
// SCOPE BOUNDARY: curated, cross-stack ecosystem vendor/framework scope prefixes
// only — never a bare org-acronym shape (the D-12 guard is extended to assert no
// synthetic org token matches this list).
//
// Provenance: vendor / framework / language-runtime namespace prefixes are public
// ecosystem facts (.NET BCL roots, JVM framework groups, npm scopes, Python
// framework roots), curated from WikiSER (Apache-2.0) + CNCF Landscape
// (Apache-2.0). See NOTICE.
var vendorPrefixAllowlist = []string{
	// --- .NET / C# BCL + Microsoft framework roots ---
	"microsoft", "system", "windows", "mscorlib", "netstandard",
	// --- .NET / NuGet vendor roots (quick-260612-hyz FIX 1) ---
	// Public NuGet ecosystem facts (same D-02 provenance convention as the rest
	// of this list): the high-frequency NuGet vendor namespaces that dominate
	// .NET/Azure repo suggestions. Matching stays SEGMENT-ALIGNED, so a
	// proprietary first segment that merely starts with one of these words
	// ("azurecorp.identity") does NOT match. NOTE: "dapper" is the NuGet ORM
	// vendor root — distinct from the CNCF "dapr" already in ecosystemAllow.
	"azure", "newtonsoft", "serilog", "xunit", "nunit", "moq", "automapper",
	"dapper", "polly", "mediatr", "fluentvalidation", "swashbuckle",
	"stackexchange",
	// --- JVM framework / language-runtime groups (dotted multi-segment) ---
	"org.apache", "org.springframework", "org.junit", "org.hibernate",
	"org.slf4j", "org.eclipse", "org.jetbrains", "com.google", "com.fasterxml",
	"java", "javax", "jakarta", "kotlin", "kotlinx", "scala", "android",
	"androidx",
	// --- npm scopes (matched as the @scope prefix) ---
	"@angular", "@nestjs", "@types", "@babel", "@vue", "@react", "@reactjs",
	"@vitejs", "@nuxt", "@svelte", "@solidjs", "@aws-sdk", "@azure",
	"@google-cloud", "@grpc", "@opentelemetry", "@kubernetes",
	// --- Python framework / scientific roots ---
	"django", "flask", "fastapi", "rest_framework", "sqlalchemy", "pydantic",
	"numpy", "pandas", "scipy", "sklearn", "tensorflow", "torch", "transformers",
	// --- JS/TS framework roots (bare first segment) ---
	"react", "angular", "vue", "next", "nuxt", "svelte", "express", "lodash",
	"rxjs",
	// --- Go ecosystem module roots (host-style first segment) ---
	"golang.org", "google.golang.org", "gopkg.in", "k8s.io", "sigs.k8s.io",
}

// vendorPrefixAllowlistLower is the lowercased, dotted-vs-single split copy used
// by matchesVendorPrefix. Built once at init so the matcher does not re-lowercase
// or re-split the table on every call. Each entry is split into its segments on
// '.' so a dotted prefix ("org.apache") is matched segment-aligned, never as a raw
// substring (which would wrongly match "org.apacheorg" or a tail occurrence).
var vendorPrefixAllowlistLower = func() [][]string {
	out := make([][]string, 0, len(vendorPrefixAllowlist))
	for _, p := range vendorPrefixAllowlist {
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp == "" {
			continue
		}
		out = append(out, strings.Split(lp, "."))
	}
	return out
}()
