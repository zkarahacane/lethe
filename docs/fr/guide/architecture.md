<!-- generated-by: gsd-doc-writer -->
# Architecture

## Composants

Lethe est livré sous forme d'un binaire Go statique unique, console d'administration embarquée. En interne, il est organisé en packages ciblés :

| Composant | Chemin | Rôle |
|-----------|--------|------|
| **Gateway** | `cmd/lethe-gateway` | Le serveur de longue durée : proxy Git smart HTTP, console d'administration embarquée, API REST de gestion, hooks de push. Le binaire de production. |
| **CLI admin** | `cmd/lethe-admin` | CLI de bootstrap pour l'opérateur (premier tenant, utilisateur, token). Parle directement à Postgres. |
| **Engine** | `internal/engine` | Applique la table de correspondance (« mapping table ») gelée : passe avant (réel→fake) au clone, passe inverse (fake→réel) au push. Longest-match-first, garde-fou binaire, génération déterministe des fakes. |
| **Inspect** | `internal/inspect` | L'analyse qui produit les suggestions, et le pont de gel (« freeze ») qui écrit les paires approuvées dans le store de mapping. |
| **Store de mapping** | `internal/mapping` | La table gelée persistante. Postgres en mode multi-tenant, fichier bbolt en mode mono-tenant. |
| **Vérification des pushes** | `internal/pushverify` | Les signaux de confiance de push (« push trust ») et le store des pushes retenus derrière le workflow retenir→approuver. |
| **Console** | `web/console` | SPA Vue 3 + Vite, embarquée dans le binaire de la gateway à la compilation via `embed.FS` de Go. Aucun serveur frontend séparé. |

## Flux de données

```
 Developer machine                  Lethe gateway host                Real upstream
 (talks to the LLM)                                                    (Git server)

┌────────────────┐  git clone/push ┌──────────────────────────┐  fetch  ┌─────────────┐
│  git + editor  │────────────────▶│ :8080  git smart HTTP    │────────▶│  real repo  │
│  + AI tooling  │◀────────────────│   fast-export → engine   │◀────────│ (real       │
└────────────────┘   fake values   │   → fast-import → cache  │  push   │  values)    │
                                   │                          │  (real) └─────────────┘
┌────────────────┐    browser      │ :8081  console + API     │
│     admin      │────────────────▶│                          │
└────────────────┘                 │ ┌──────────────────────┐ │
                                   │ │    mapping store     │ │
                                   │ │  (Postgres / bbolt)  │ │
                                   │ │ NEVER leaves the host│ │
                                   │ └──────────────────────┘ │
                                   └──────────────────────────┘
```

La machine du développeur ne détient jamais que des valeurs fake. L'upstream ne stocke jamais que des valeurs réelles. La table de correspondance qui relie les deux reste sur l'hôte de la gateway.

## Le modèle de réécriture avec cache

::: warning Pas un proxy streaming
Lethe est un **proxy de réécriture avec cache**, pas un proxy streaming. C'est une conséquence du fonctionnement de Git : les identifiants d'objets sont dérivés du contenu, donc réécrire un seul octet d'un blob change son hash et tous les trees et commits au-dessus. Le contenu ne peut pas être réécrit incrémentalement à l'intérieur d'un flux de packfile.
:::

À la place, la gateway maintient des dépôts côté serveur et réécrit des historiques entiers :

1. Elle réplique l'upstream réel dans son répertoire de cache (`LETHE_CACHE_DIR`).
2. Elle reconstruit un **jumeau anonymisé** du dépôt : `git fast-export` streame l'historique réel, l'engine applique la table gelée à chaque blob texte, et `git fast-import` écrit l'historique anonymisé.
3. Le dépôt anonymisé est servi aux clients via le CGI standard `git-http-backend`.

Comme chaque blob, tree et commit est réécrit, le dépôt anonymisé est un **historique parallèle** — ses identifiants d'objets diffèrent de ceux de l'upstream. La gateway conserve la correspondance côté serveur afin de pouvoir rejouer les pushes sur l'historique réel.

Pour tout cela, Lethe invoque le binaire `git` du système (il résout `git-http-backend` via `git --exec-path` au démarrage et refuse de démarrer sans lui). Cela évite les explosions mémoire du parsing de packfiles in-process sur les gros dépôts ; l'image de conteneur embarque `git`.

Un TTL de fraîcheur (`LETHE_TTL_SECONDS`) contrôle combien de temps un dépôt anonymisé en cache est servi avant que la gateway ne re-fetche depuis l'upstream. Geler de nouvelles paires invalide le cache immédiatement, de sorte que le clone suivant reflète la table à jour.

## Flux d'une requête : clone

```
Developer                    Lethe Gateway                  Upstream Git
    |                             |                              |
    |-- git clone (HTTP + PAT) -->|                              |
    |                             |-- fetch (if stale) --------->|
    |                             |<-- real history -------------|
    |                             |                              |
    |                             | fast-export real history     |
    |                             | engine: apply frozen table   |
    |                             |   (real → fake)              |
    |                             | fast-import anonymized twin  |
    |                             |                              |
    |<-- anonymized repository ---|                              |
```

1. Le `git clone` du développeur atteint la gateway en smart HTTP, authentifié par un PAT.
2. La gateway fetche depuis l'upstream réel si son miroir est périmé.
3. L'engine applique la table de correspondance gelée à chaque blob texte — une pure consultation de table, longest-match-first. **Aucune détection, aucun nouveau mapping** : les valeurs absentes de la table passent sans modification.
4. Le développeur reçoit un dépôt Git pleinement valide contenant l'historique anonymisé.

## Flux d'une requête : push

```
Developer                    Lethe Gateway                  Upstream Git
    |                             |                              |
    |-- git push (fake values) -->|                              |
    |                             | receive into shadow repo     |
    |                             | engine: reverse the table    |
    |                             |   (fake → real)              |
    |                             | replay onto real history     |
    |                             |                              |
    |                             |-- push trust HIGH? ----------|
    |                             |   yes: forward upstream ---->|
    |                             |<------------------------- ok |
    |<-- ok ----------------------|                              |
    |                             |                              |
    |                             |   no: HOLD (pending push)    |
    |<-- push held for review ----|        upstream untouched    |
    |                             |                              |
    |          admin approves in console → forward upstream ---->|
```

1. Le développeur pousse des commits contenant des valeurs fake (éventuellement éditées). Le push atterrit dans un dépôt shadow côté serveur ; un hook pre-receive le remet à la gateway.
2. L'engine inverse la table gelée (fake → réel) sur les nouveaux commits et les rejoue sur l'historique réel. La table étant bijective et déterministe, l'aller-retour est sans perte.
3. Le garde-fou de confiance de push décide (déploiements multi-tenant) : les dépôts au niveau **HIGH** transmettent de façon transparente ; pour les dépôts au niveau **LOW**, le push est **retenu** — le `git push` du développeur signale la mise en attente, l'upstream n'est pas touché, et le push attend qu'un admin l'approuve ou le rejette dans la console. Voir [Revue des pushes](/fr/guide/concepts#revue-des-pushes) pour les règles de confiance.

## Où vit la table de correspondance

```
┌──────────────────────────────────────────────────────┐
│                  Lethe gateway host                   │
│                                                       │
│  ┌──────────────┐      ┌───────────────────────────┐  │
│  │  Git proxy   │─────▶│      mapping store        │  │
│  │   (:8080)    │      │ (Postgres / bbolt file)   │  │
│  └──────────────┘      └───────────────────────────┘  │
│  ┌──────────────┐                                     │
│  │ Console+API  │      The mapping NEVER crosses      │
│  │   (:8081)    │      this boundary.                 │
│  └──────────────┘                                     │
└──────────────────────────────────────────────────────┘
          │                              │
     Developer                      Upstream Git
   (sees fakes only)            (stores real values)
```

La table de correspondance est :

- stockée exclusivement sur l'hôte de la gateway (Postgres ou un fichier bbolt local),
- jamais incluse dans une réponse servie à la machine d'un développeur,
- jamais transmise à l'upstream,
- lisible uniquement par le processus de la gateway et, via l'API de gestion, par des sessions admin authentifiées — avec les valeurs réelles masquées par défaut et chaque révélation auditée.

## Topologie réseau

| Listener | Variable d'env (défaut) | Trafic | Auth |
|----------|-------------------------|--------|------|
| Git smart HTTP + `/readyz` | `LETHE_LISTEN_ADDR` (`:8080`) | `git clone`, `git push`, sondes de santé | PAT uniquement |
| Console + API REST de gestion | `LETHE_API_ADDR` (`:8081`) | SPA navigateur, `/api/v1/*` | Session ou PAT |
| Métriques (optionnel) | `LETHE_METRICS_ADDR` (désactivé par défaut) | Scrape Prometheus | — |

::: tip Séparez les deux plans
En production, exposez `:8080` aux développeurs et gardez `:8081` sur un réseau interne/de gestion. Les développeurs n'ont jamais besoin d'accéder au plan de gestion, et une session console n'est structurellement jamais acceptée sur les endpoints git.
:::

Voir [Configuration](/operators/configuration) pour la référence complète des variables d'environnement (TLS, logs, chemins de cache, etc.).

## Forme de déploiement

Lethe est conçu pour un déploiement en conteneur mais n'a pas encore d'artefacts publiés — **tout se construit depuis le dépôt** :

- **Docker** — `docker build -t lethe:dev .` produit une image multi-stage : la SPA est compilée avec Node, les binaires Go avec `CGO_ENABLED=0`, et l'étage runtime est une Alpine avec `git` (et `git-daemon`, qui fournit `git-http-backend`). L'image tourne en utilisateur non-root (uid 65532) sous `tini`, embarque `lethe-gateway` et `lethe-admin`, et utilise un volume sur `/var/lib/lethe` pour le cache.
- **Démo Docker Compose** — `make demo` démarre la stack multi-tenant complète (Postgres 16, gateway, console embarquée) et provisionne un tenant de démo. Connectez-vous sur `http://localhost:8081` avec `admin@demo.local` / `demo-password-123` ; le trafic git passe par `http://localhost:8080`.
- **Helm** — un chart est fourni dans le dépôt sous `deployments/helm/lethe` pour les déploiements Kubernetes.
- **Depuis les sources** — `go build ./cmd/lethe-gateway` fonctionne partout où Go 1.25.3+ et un `git` système sont disponibles.

```
                ┌──────────────────────────────────┐
                │       Kubernetes / Docker        │
                │                                  │
  developers ──▶│  lethe-gateway  :8080            │──▶  upstream Git
  admins ──────▶│  lethe-gateway  :8081            │
                │                                  │
                │  postgres (mappings, sessions,   │
                │            tenants, held pushes) │
                └──────────────────────────────────┘
```

- Un seul conteneur `lethe-gateway` gère les deux listeners.
- Postgres porte le store de mapping, les sessions, la tenancy et les pushes retenus en mode multi-tenant. Le mode mono-tenant peut fonctionner sans Postgres : un fichier `repos.yaml` route les chemins vers des URL upstream et un fichier bbolt local stocke les mappings — mais bbolt doit être sélectionné explicitement avec `LETHE_MAPPING_BACKEND=bolt` (le backend par défaut est `postgres` dans les deux modes).
- Pas de sidecar, pas de service mesh, pas de processus additionnel à l'exécution.

Pour les étapes d'installation, voir [Installation](/operators/installation). Pour le bootstrap du premier admin, voir [Bootstrap](/operators/bootstrap).
