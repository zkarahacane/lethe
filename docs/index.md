---
layout: home

hero:
  name: Lethe
  text: Anonymize code on clone, deanonymize on push
  tagline: A self-hosted Git gateway that substitutes your infrastructure identifiers with plausible fakes before code reaches an LLM — and restores them when you push back. You decide exactly what gets anonymized. A reverse git-crypt for the LLM era, under your jurisdiction.
  image:
    src: /screenshots/dashboard.png
    alt: The Lethe admin console dashboard
  actions:
    - theme: brand
      text: What is Lethe?
      link: /guide/introduction
    - theme: alt
      text: Install it
      link: /operators/installation
    - theme: alt
      text: Admin console guide
      link: /admin/overview

features:
  - title: The mapping never leaves the gateway
    details: The real↔fake table lives on the server — never on the machine that talks to the LLM. Developers and their AI assistants only ever see plausible, deterministic fakes.
  - title: You curate what gets anonymized
    details: Analyze a repository, review the suggested identifiers in the console — grouped by category, with confidence tiers and bulk actions — then freeze the pairs you approve. Only frozen values are ever substituted.
  - title: Transparent Git proxy with push review
    details: Point your remote at Lethe instead of the upstream. Clone and push as usual; substitution happens in flight, and pushes can be held for explicit admin approval before anything reaches the real repository.
  - title: Single self-hosted binary
    details: Pure Go, no CGO, no telemetry, no phone-home. One binary with an embedded web console, plus Postgres in multi-tenant mode. Build from source, the bundled Dockerfile, or the in-repo Helm chart. Apache 2.0.
---

<!-- generated-by: gsd-doc-writer -->

## How it works

1. **Analyze** — Lethe scans the upstream repository and suggests the infrastructure identifiers it finds: FQDNs, IP addresses, Kubernetes namespaces, hostnames, custom terms.
2. **Review & freeze** — an admin reviews the suggestions in the console and freezes the approved real↔fake pairs into the repository's mapping table.
3. **Clone** — developers clone through the gateway and receive code where every frozen value is replaced by its plausible fake.
4. **Push** — the gateway restores the real values and forwards the push upstream — held for admin approval until the repository has earned push trust.

::: warning Curation comes first
Lethe substitutes exactly what you froze — nothing more. A value that is not in the frozen mapping table passes through unchanged. Read [Core concepts](/guide/concepts) to understand the model before relying on it.
:::

## Who is this documentation for?

| You are… | Start here |
|----------|------------|
| **Running** Lethe (installing, configuring, deploying) | [For Operators →](/operators/installation) |
| **Administering** an organization (repos, members, tokens, mapping, push review) | [For Admins →](/admin/overview) |
| **Using** Lethe to clone and push code | [For Developers →](/developer/getting-started) |

New to the project? Read [What is Lethe?](/guide/introduction) and [Core concepts](/guide/concepts) first.
