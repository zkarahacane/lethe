# Lethe — Gateway Git d'anonymisation

## Pitch
Gateway Git auto-hébergeable qui anonymise le code au clone et démasque au push.
git-crypt à l'envers, pour l'ère LLM, sous juridiction non-US.

## Thèse fondatrice
Le mapping ne doit JAMAIS toucher la machine qui parle au LLM.

## Modèle M5 (LOCKED)
Le clone est un PUR applicateur de table (table-applier) : un forward sweep piloté par le store applique les mappings frozen — rien d'autre.
- inspect (scan → review → freeze) est la SEULE source d'anonymisation.
- RIEN n'est anonymisé tant qu'un mapping n'est pas frozen.
- Les 4 détecteurs runtime sont RETIRÉS du chemin de clone ; la détection n'existe qu'au scan inspect, derrière revue humaine.
- `TestNoHotPathImport` garde `internal/inspect` hors du hot path du clone.

## Architecture
Vérifiée sur l'arbre (2026-06-12) :
- **lethe-gateway** (`cmd/lethe-gateway/`) : binaire produit — proxy Git smart HTTP + API de management + console embarquée.
- **Console admin** (`web/console/`) : SPA Vue 3, embarquée via embed.FS (`web/console/embed.go`) dans le binaire gateway.
- **Auth** : sessions Postgres + IdP local-password pour la console ; PAT pour le flux git.
- **Multi-tenant** : commutateur `LETHE_MULTI_TENANT` (`cmd/lethe-gateway/main.go`).
- **engine** (`internal/engine/`) : moteur de substitution — sweep avant (clone) et arrière (push).
- **mapping** (`internal/mapping/`) : store de correspondance fake↔réel.
- **inspect** (`internal/inspect/`) : détection + scoring pondéré, au scan UNIQUEMENT — jamais sur le chemin de clone.
- **pushverify** (`internal/pushverify/`) : revue des push, gated par la maturité du mapping.
- **lethe-admin** (`cmd/lethe-admin/`) : CLI de bootstrap opérateur — CRUD tenants/users/tokens/repos/grants directement en Postgres (env PG*), avant toute credential API.

## Stack
- Go 1.25+ (go.mod), stdlib net/http — pas de framework web lourd
- Tests : go test + testify
- Build : binaire unique, CGO_ENABLED=0
- Postgres : sessions, identité, multi-tenant
- Console : Vue 3 + Vite (`web/console/`)
- CI : GitLab CI/CD — deploy : Docker + Helm
- Licence Apache 2.0 — pas de phone-home, pas de télémétrie

## Conventions code
- Errors : `fmt.Errorf("pkg: %w", err)` — toujours wrapper avec le préfixe du package
- Interfaces définies par le consommateur (ex. `internal/api` déclare les services qu'il consomme)
- Table tests (`cases := []struct{...}`) + testify
- Pas de globals mutables (les vars package observées sont des défauts/sentinelles en lecture seule)
- Nommage packages : singulier, court, lowercase

## Anti-goals
- PAS un détecteur de secrets (gitleaks fait ça)
- PAS du chiffrement (git-crypt fait ça)
- PAS un anonymiseur PII généraliste (Presidio fait ça)
- PAS un outil qui exclut des fichiers (.cursorignore fait ça)
- On ne parse PAS les AST des langages — on travaille au niveau texte/pattern
- PAS d'auto-anonymisation runtime au clone — la détection n'a lieu que dans inspect, derrière revue humaine

## Documentation utilisateur
Toute phase ou quick task qui change un comportement visible utilisateur (console UI, API de management, flux clone/push, configuration) DOIT inclure une tâche de mise à jour `docs/` dans son PLAN.
- `docs/` = site VitePress : `docs/guide`, `docs/admin`, `docs/developer`, `docs/operators`.
- Au verify : si `internal/`, `cmd/` ou `web/` a changé mais pas `docs/`, le gap doit être justifié ou corrigé via `/gsd-docs-update`.
- Rationale : dérive mesurée de 93/95 commits code sans mise à jour doc entre 2026-06-03 et 2026-06-11.

## Workflow
- Framework GSD pour le cadrage (voir .planning/)
- Atomic commits (1 tâche = 1 commit)
- Branch par phase GSD
- Review obligatoire avant merge

## Gotchas opérationnels
- `make demo` : stack Docker complète (gateway + console + postgres + seed auto)
- Console = embed.FS : un changement UI exige un rebuild d'image pour être visible
- `../gitea-lab` (répertoire frère) : upstream Gitea HTTPS local pour tester le round-trip (`host.docker.internal:3443`)
- `.gitignore` : slash de tête (`/lethe-gateway`, `/lethe-admin`) pour ne pas matcher les répertoires `cmd/`
- `.planning/STATE.md` est gitignored (état GSD de session)

## Langue
- Code, comments, docs, README : **anglais**
- Commits : anglais

<!-- GSD:skills-start source:skills/ -->
## Project Skills

No project skills found. Add skills to any of: `.claude/skills/`, `.agents/skills/`, `.cursor/skills/`, `.github/skills/`, or `.codex/skills/` with a `SKILL.md` index file.
<!-- GSD:skills-end -->

<!-- GSD:workflow-start source:GSD defaults -->
## GSD Workflow Enforcement

Before using Edit, Write, or other file-changing tools, start work through a GSD command so planning artifacts and execution context stay in sync.

Use these entry points:
- `/gsd-quick` for small fixes, doc updates, and ad-hoc tasks
- `/gsd-debug` for investigation and bug fixing
- `/gsd-execute-phase` for planned phase work

Do not make direct repo edits outside a GSD workflow unless the user explicitly asks to bypass it.
<!-- GSD:workflow-end -->

<!-- GSD:profile-start -->
## Developer Profile

> Profile not yet configured. Run `/gsd-profile-user` to generate your developer profile.
> This section is managed by `generate-claude-profile` -- do not edit manually.
<!-- GSD:profile-end -->

Always use fable (Fable 5) or Opus 4.8 for any agent

Remember to update the docker stable local environment when commit