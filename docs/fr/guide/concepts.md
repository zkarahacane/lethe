<!-- generated-by: gsd-doc-writer -->
# Concepts clés

Cette page définit les termes utilisés dans toute la documentation.

| Terme | Signification |
|-------|---------------|
| **Table de correspondance** (« mapping table ») | L'ensemble gelé des paires réel↔fake d'un dépôt. L'unique source d'anonymisation. |
| **Suggestions** | Les identifiants candidats produits par l'analyse du dépôt upstream, en attente de revue par un admin. |
| **Gel** (« freeze ») | L'action qui verrouille les paires revues dans la table de correspondance. |
| **Revue des pushes** | Le workflow retenir→approuver qui conditionne les pushes vers l'upstream réel. |
| **Tenant** | Une organisation isolée : ses propres dépôts, membres, tokens, mappings, journal d'audit. |
| **Admin / membre** | Les deux rôles d'un tenant. Les admins gèrent ; les membres utilisent. |
| **PAT** | Personal access token — le credential du plan git. |
| **Session** | Connexion navigateur — le credential de la console. |
| **Plan git / plan de gestion** | Les deux listeners : trafic git smart HTTP d'un côté, console + API REST de l'autre. |

## La table de correspondance

La table de correspondance stocke les associations réel↔fake gelées d'un dépôt. C'est **l'unique source d'anonymisation** : au clone, la gateway substitue chaque occurrence de chaque valeur réelle gelée par son fake ; au push, elle inverse la même table.

C'est aussi **l'artefact le plus sensible du système** — quiconque la détient peut désanonymiser le code :

- La table vit exclusivement sur le serveur de la gateway Lethe.
- En mode multi-tenant, elle est stockée dans Postgres ; en mode mono-tenant, dans un store fichier local (bbolt).
- **Elle n'est jamais envoyée à la machine du développeur** — ni dans le contenu cloné, ni dans les réponses API aux développeurs, ni dans aucune connexion sortante.

Les admins inspectent la table d'un dépôt dans l'onglet Mapping de la console. Les valeurs fake sont affichées ; les valeurs réelles restent masquées et chaque révélation est une action explicite et auditée.

![Onglet Mapping d'un dépôt](/screenshots/mapping-tab.png)

## Rien n'est anonymisé tant que vous ne l'avez pas gelé

::: warning Les valeurs non gelées passent en clair
Il n'y a aucune détection à l'exécution sur le chemin de clone. Une valeur absente de la table de correspondance gelée — même un FQDN interne évident — est servie au développeur **sans modification**. C'est une décision de conception délibérée : les substitutions sont curées par un humain, déterministes et auditables, jamais devinées à la volée.

Le corollaire : **exécutez le workflow analyser → revoir → geler avant d'orienter des développeurs vers un dépôt**, et utilisez la prévisualisation du dépôt entier pour confirmer le résultat.
:::

## Suggestions

Les suggestions sont le moyen de construire la table. Depuis l'onglet Mapping du dépôt, un admin lance **Analyze** : la gateway scanne le contenu réel de l'upstream et produit des identifiants candidats répartis par catégorie — FQDN, adresses IPv4, namespaces Kubernetes, hostnames et termes propres à l'organisation.

Chaque candidat porte :

- une valeur **fake** proposée, générée de façon déterministe,
- un **niveau de confiance** — élevé, moyen ou faible. Les candidats à faible confiance arrivent **décochés** par défaut, pour qu'aucun signal faible ne se glisse silencieusement dans la table,
- une explication **why** du signal qui l'a produit.

Le panneau de revue groupe les candidats par catégorie et offre un filtre par confiance, un filtre texte libre sur les valeurs, un interrupteur « afficher uniquement les décochés » et des actions cocher/décocher en masse sur les lignes actuellement visibles.

![Revue des suggestions](/screenshots/suggest-populated.png)

## Le gel

Le gel (« freeze ») verrouille les paires cochées dans la table de correspondance. Propriétés clés :

- **Verrouillé, non éditable** — une paire gelée ne peut pas être écrasée silencieusement. Regeler la même paire est un no-op inoffensif ; tenter de geler un fake *différent* pour une valeur déjà gelée est refusé.
- **Cohérence multi-segments** — quand une suggestion décompose un identifiant composite (comme un FQDN) en segments, son gel gèle aussi les segments propres à l'organisation, qui sont alors substitués partout où ils apparaissent — y compris à l'intérieur d'autres identifiants et quelle que soit la casse.
- **Aller-retour vérifié** — au moment du gel, la gateway prouve qu'anonymiser puis désanonymiser avec la table tout juste gelée est identique à l'octet près. Cette preuve alimente aussi les signaux de [confiance de push](#revue-des-pushes).
- **Effet immédiat** — le gel invalide le dépôt anonymisé en cache ; le clone suivant est reconstruit avec la table à jour.

## Déterminisme, bijection, plausibilité

Trois propriétés rendent la substitution sûre pour de vrais workflows de développement :

**Déterministe** — la même valeur réelle correspond toujours au même fake. Clonez deux fois, obtenez des substitutions identiques.

**Bijectif** — la correspondance est un-pour-un dans les deux sens : chaque valeur réelle a exactement un fake, chaque fake exactement un réel. Pas de collision, pas d'ambiguïté sur le chemin du retour. Combinée au déterminisme, cette propriété garantit un **aller-retour sans perte** : `réel → anonymiser → éditer → désanonymiser → réel`.

**Plausible** — les fakes ressemblent à de l'infrastructure légitime, pas à des placeholders :

| Catégorie | Valeur réelle | Valeur anonymisée |
|-----------|---------------|-------------------|
| FQDN | `app.prod.company.internal` | `atlas.north.horizon.local` |
| IP privée | `10.42.3.15` | `10.91.7.22` |
| Namespace Kubernetes | `payment-service-prod` | `river-cascade-staging` |
| Hostname | `worker-node-03.dc2` | `maple-leaf-07.zone4` |

::: tip Pourquoi pas des UUID ?
Un UUID à la place d'un hostname est immédiatement suspect — il signale un caviardage, et un LLM raisonne mal dessus. `maple-leaf-07.zone4` ressemble à un vrai hostname ; le LLM le traite comme tel et produit une sortie utile. Quand le développeur pousse, la valeur retrouve son original sans perte.
:::

::: info Propriétés de correction supplémentaires
- **Longest-match-first** — quand des valeurs gelées se chevauchent dans le texte, la correspondance la plus longue l'emporte, ce qui évite de corrompre des tokens partiellement.
- **Garde-fou binaire** — le contenu binaire passe sans modification. Lethe ne réécrit que le texte.
- **Garde-fou de taille** — les blobs texte au-delà de la limite de taille passent sans modification plutôt que de faire échouer le clone ; ce passage en clair ne crée aucun mapping, donc la sûreté de l'aller-retour est préservée.
:::

## Prévisualisation

Avant de se fier à une table, les admins peuvent vérifier ce que les développeurs verront réellement :

- **Dry-run** — collez un extrait dans l'onglet Mapping et voyez-le rendu à travers la table gelée courante.
- **Prévisualisation du dépôt entier** — parcourez le rendu anonymisé de l'ensemble du dépôt, fichier par fichier, exactement tel qu'un clone le livrerait.

![Prévisualisation du dépôt entier](/screenshots/repo-preview-populated.png)

## Revue des pushes

Les pushes sont l'endroit où une erreur atteindrait l'upstream réel ; la gateway les conditionne donc à la **confiance de push** (« push trust », déploiements multi-tenant). Un dépôt se trouve à l'un de deux niveaux, recalculés à partir de signaux bruts à chaque push :

- **LOW** — chaque push est **retenu** : le `git push` du développeur signale la mise en attente (l'upstream n'est pas touché), et le push attend dans l'onglet Push review de la console qu'un admin **l'approuve** (transmis vers l'upstream) ou **le rejette** (abandonné).
- **HIGH** — les pushes sont désanonymisés et transmis de façon transparente.

Un dépôt n'atteint HIGH que lorsque **toutes** les conditions suivantes sont réunies :

1. la table de correspondance n'est pas vide,
2. la preuve d'aller-retour effectuée au gel a réussi, et n'a pas été invalidée par un gel ultérieur,
3. un nombre configurable de pushes propres et approuvés a abouti (défaut `3`, réglable via `LETHE_PUSH_TRUST_THRESHOLD`),
4. au moins un push propre a abouti **après** le gel le plus récent — tout nouveau gel ramène le dépôt en mise en attente jusqu'à ce qu'un nouveau push soit approuvé.

Tout nouveau dépôt démarre donc avec tous ses pushes retenus — la direction fail-safe.

![Un push retenu en attente de revue](/screenshots/push-review-hold.png)

## Tenants et rôles

En mode multi-tenant, un **tenant** est une organisation isolée : ses dépôts, membres, tokens, grants, tables de correspondance et journal d'audit lui sont propres et invisibles des autres tenants.

- **Admin** — gère les dépôts, les membres, les grants, les tokens, les suggestions, les gels, la revue des pushes et les paramètres du tenant.
- **Membre** — parcourt les dépôts du tenant, consulte son compte et les métadonnées de ses tokens, et clone/pousse les dépôts sur lesquels il détient un grant. La création et la révocation des tokens sont réservées aux admins.

Les utilisateurs sont identifiés globalement par email et peuvent appartenir à plusieurs tenants avec des rôles différents ; la console fournit un sélecteur de tenant actif.

## Plan git vs plan de gestion

Lethe expose deux listeners séparés avec des credentials séparés :

| Plan | Listener | Trafic | Authentification |
|------|----------|--------|------------------|
| **Plan git** | `LETHE_LISTEN_ADDR` (défaut `:8080`) | `git clone`, `git push`, `/readyz` | **PAT uniquement** — les cookies de session ne sont structurellement jamais honorés sur les endpoints git |
| **Plan de gestion** | `LETHE_API_ADDR` (défaut `:8081`) | SPA console embarquée + API REST (`/api/v1/*`) | **Session** console (cookie + CSRF) ou **PAT** pour l'automatisation API |

Cette séparation signifie qu'une session navigateur volée ne peut jamais déplacer du contenu git, et que les développeurs n'ont jamais besoin de credentials console pour cloner.

## Mono-tenant vs multi-tenant

Le mode de déploiement est contrôlé par la variable d'environnement `LETHE_MULTI_TENANT`.

| | Mono-tenant | Multi-tenant |
|-|-------------|--------------|
| **Registre des dépôts** | Fichier `repos.yaml` (chemin → URL upstream) | Postgres, géré via la console / `lethe-admin` |
| **Store de mapping** | Fichier (bbolt) — à activer explicitement avec `LETHE_MAPPING_BACKEND=bolt` ; le défaut est `postgres` dans les deux modes | Postgres (`LETHE_MAPPING_BACKEND=postgres`, requis) |
| **Console d'admin & API REST** | Non disponibles | SPA Vue 3 embarquée sur `LETHE_API_ADDR` |
| **Suggestions & gel** | Piloté en CLI | Piloté par la console (SuggestionPanel) |
| **Revue des pushes** | Non disponible (les pushes sont transmis directement) | Retenir→approuver, conditionné à la maturité |
| **Cas d'usage** | Une seule équipe, setup minimal | Plusieurs équipes, gestion centralisée |

::: info Cette documentation couvre le mode multi-tenant
Les [guides admin](/admin/overview) et [opérateur](/operators/installation) supposent `LETHE_MULTI_TENANT=1` avec un backend Postgres.
:::

## Ce que Lethe ne fait PAS

Lethe a un périmètre volontairement étroit. Ne l'utilisez pas en remplacement de :

| Outil | Ce qu'il fait | Pourquoi Lethe ne le fait pas |
|-------|---------------|-------------------------------|
| [gitleaks](https://github.com/gitleaks/gitleaks) | Détecte secrets et credentials dans le code | Lethe substitue des identifiants d'infra, il ne traque pas les secrets |
| [git-crypt](https://github.com/AGWA/git-crypt) | Chiffre les fichiers stockés dans le dépôt | Lethe substitue des valeurs en transit, il ne chiffre pas |
| [Presidio](https://github.com/microsoft/presidio) | Anonymise les PII (noms, emails, numéros de téléphone) | Lethe cible la topologie d'infrastructure, pas les données personnelles |
| `.cursorignore` / `.gitignore` | Exclut des fichiers des outils IA ou du versioning | Lethe réécrit le contenu, il n'exclut pas de fichiers |

Lethe ne **parse pas non plus les AST** des langages. Il opère au niveau texte : chaque occurrence textuelle d'une valeur gelée est matchée indépendamment, sans compréhension sémantique du code environnant.
