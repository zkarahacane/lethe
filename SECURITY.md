# Security Policy

## Security Model

Lethe is a self-hosted Git gateway that anonymizes infrastructure identifiers
(FQDNs, IPs, Kubernetes namespaces, hostnames) on clone and deanonymizes them
on push. Its core guarantee: the fake↔real mapping table lives only on the
gateway server and never reaches the developer machine that talks to an LLM.
A violation of that guarantee — the mapping, or real identifiers recoverable
from anonymized output, reaching a client — is the most severe class of bug
this project can have.

Lethe is **not** a secrets detector (use gitleaks), **not** encryption (use
git-crypt), and **not** a generic PII anonymizer (use Presidio). Reports about
those capabilities are out of scope by design — see the scope sections below.

## Supported Versions

Lethe is pre-1.0 and has no published releases yet. Security fixes land
directly on `main`. Once tagged releases exist, only the latest release will
receive security fixes.

## Reporting a Vulnerability

Please do **not** open public issues or pull requests for security
vulnerabilities.

Report privately by email: **karahacane.zakari@gmail.com**

Once the repository is published on a public forge, private security
advisories (e.g., GitHub Security Advisories) will become the preferred
channel.

In your report, please include:

- The affected component (engine, gateway, management API, console, …)
- Reproduction steps or a proof of concept
- Your assessment of the impact
- A suggested fix, if you have one

What to expect — this project has a solo maintainer, so the commitments below
are honest rather than ambitious:

- Acknowledgement within 5 business days
- Fix timeline depends on severity; mapping-leakage issues take priority
- Coordinated disclosure with a default 90-day window
- Credit in release notes, if you want it

There is no bug bounty program.

## Scope

### In scope

- **Anonymization engine**: mapping-table leakage to the client; bijection or
  determinism violations that corrupt clone→push round-trips; anonymized
  values recoverable without access to the mapping (deanonymization bypass).
- **Gateway authentication and authorization**: personal access token
  handling, console sessions, tenant isolation.
- **Management/REST API**: authorization bypass, cross-tenant data access.
- **Push-side verification**: bypassing the hold/approve gate, tampering with
  held pushes.
- **Anonymized cache or mapping-store handling** that exposes real
  identifiers.

### Out of scope

- Secrets left in code that Lethe did not strip — Lethe is not a secrets
  detector. Use a dedicated tool such as gitleaks.
- Generic PII detection gaps — an explicit anti-goal.
- Vulnerabilities in upstream Git hosts (GitHub, GitLab, Gitea) that Lethe
  proxies to.
- Misconfiguration of self-hosted deployments — for example running without
  TLS, a weak `LETHE_SECRET`, or exposing the management port publicly.
- Vulnerabilities in third-party dependencies with no demonstrated exploit
  path through Lethe — please report those upstream.
