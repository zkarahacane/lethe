<!-- generated-by: gsd-doc-writer -->
# What is Lethe?

## The problem

Every time a developer pastes code into an AI assistant — or lets an LLM-backed tool index a repository — they send that code to a third-party service. Most of that code is harmless. But production codebases contain **infrastructure identifiers**:

- Fully-qualified domain names: `app.prod.company.internal`
- Private IP addresses: `10.42.3.15`
- Kubernetes namespaces: `payment-service-prod`
- Hostnames and datacenter identifiers: `worker-node-03.dc2`

These identifiers reveal internal architecture, naming conventions, segmentation strategy, and sometimes environment topology. Sending them to an external service is a security and compliance concern — regardless of whether secrets or credentials are involved.

Secret scanners solve a different problem. Lethe solves this one.

## The solution

Lethe is a **self-hosted Git gateway** that sits between developers and a real Git remote. Developers point their clone URL at Lethe instead of the upstream:

- **On clone** — the gateway replaces every identifier in the repository's **frozen mapping table** with a plausible fake. The developer (and their AI assistant) only ever see the anonymized version.
- **On push** — the gateway reverses the substitution using the same table, then forwards the push upstream. The real repository always contains real values. Pushes can additionally be **held for admin review** before anything reaches the upstream.

The developer works normally. The AI assistant works naturally — fakes look like real infrastructure, not UUIDs. Nothing changes in the developer's workflow.

## What gets anonymized — exactly what you froze

Lethe does not guess at clone time. There is no automatic detection on the clone path.

::: warning The honest security promise
Lethe substitutes **only the values present in the repository's frozen mapping table**, deterministically and consistently. Anything **not** in the table passes through to the developer **unchanged**.

Building that table is an explicit, human-reviewed workflow — and a prerequisite before the gateway protects anything:

1. **Analyze** — Lethe scans the upstream repository and produces suggestions, grouped by category with confidence tiers.
2. **Review** — an admin checks, unchecks, filters and bulk-edits the suggestions in the console.
3. **Freeze** — the approved real↔fake pairs are locked into the mapping table. From that moment, every clone applies them.

Until an admin freezes a mapping, clones are passed through as-is. Treat the inspect → review → freeze workflow as part of onboarding every repository.
:::

See [Core concepts](/guide/concepts) for the full model and [Mapping & suggestions](/admin/mapping) for the console walkthrough.

## The founding thesis

::: danger Core principle
**The real↔fake mapping table must NEVER touch the machine that talks to the LLM.**

The mapping lives on the Lethe gateway server. The developer's machine only ever sees fake values. If the mapping were on the developer's machine, the LLM tooling running there could trivially read it.
:::

## An analogy

Think of git-crypt, but inverted: instead of encrypting secrets that stay in the repo, Lethe substitutes infrastructure identifiers that leave the repo. It operates at the Git transport layer, transparently, without requiring any change to the developer's tooling.

> Lethe: a reverse git-crypt, built for the LLM era, designed for deployment under non-US jurisdiction.

## What Lethe is NOT

Lethe has a deliberately narrow scope. It is **not** a secrets detector (use gitleaks), **not** encryption (use git-crypt), **not** a general PII anonymizer (use Presidio), and **not** a file-exclusion mechanism (use `.cursorignore`). It works at the text/pattern level — it never parses language ASTs. The full comparison table is in [Core concepts](/guide/concepts#what-lethe-does-not-do).

## Project facts

- Apache 2.0, written in Go.
- Ships as a **single static binary** (no CGO) with the Vue 3 admin console embedded — no separate frontend server.
- No telemetry, no phone-home.
- Two deployment modes: single-tenant (file-based mapping store, `repos.yaml` routing) and multi-tenant (Postgres-backed management plane with the web console).
- Installed **from source**: `go build`, the bundled `Dockerfile`, or the in-repo Helm chart. There are no published container images or binary releases yet. A one-command demo stack is available via `make demo`. See [Installation](/operators/installation).
- The gateway shells out to the system `git` binary at runtime (the container image bundles it).

## Who is this documentation for?

| Role | What you need | Start here |
|------|--------------|------------|
| **Operator** — deploys and operates Lethe | Installation, configuration, bootstrap, deployment | [/operators/installation](/operators/installation) |
| **Admin** — manages repos, members, mapping via the console | Console walkthrough, repo onboarding, suggestions & freeze, push review | [/admin/overview](/admin/overview) |
| **Developer** — clones and pushes through Lethe | Connecting git, what changes, what stays the same | [/developer/getting-started](/developer/getting-started) |

## The admin console

The multi-tenant deployment ships with an embedded Vue 3 web console. Admins manage repositories, members, tokens, mapping suggestions, and push review through it.

![Admin console dashboard](/screenshots/dashboard.png)
