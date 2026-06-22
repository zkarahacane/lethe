<!-- generated-by: gsd-doc-writer -->
# Qu'est-ce que Lethe ?

## Le problème

Chaque fois qu'un développeur colle du code dans un assistant IA — ou laisse un outil basé sur un LLM indexer un dépôt — il envoie ce code à un service tiers. La majeure partie de ce code est anodine. Mais les bases de code de production contiennent des **identifiants d'infrastructure** :

- Noms de domaine complets (FQDN) : `app.prod.company.internal`
- Adresses IP privées : `10.42.3.15`
- Namespaces Kubernetes : `payment-service-prod`
- Hostnames et identifiants de datacenter : `worker-node-03.dc2`

Ces identifiants révèlent l'architecture interne, les conventions de nommage, la stratégie de segmentation, et parfois la topologie des environnements. Les envoyer à un service externe est un enjeu de sécurité et de conformité — qu'il y ait ou non des secrets ou des credentials en jeu.

Les scanners de secrets résolvent un autre problème. Lethe résout celui-ci.

## La solution

Lethe est une **gateway Git auto-hébergeable** qui s'intercale entre les développeurs et un remote Git réel. Les développeurs pointent leur URL de clone sur Lethe plutôt que sur l'upstream :

- **Au clone** — la gateway remplace chaque identifiant présent dans la **table de correspondance gelée** (« frozen mapping table ») du dépôt par un fake plausible. Le développeur (et son assistant IA) ne voit jamais que la version anonymisée.
- **Au push** — la gateway inverse la substitution avec la même table, puis transmet le push vers l'upstream. Le dépôt réel contient toujours les valeurs réelles. Les pushes peuvent en outre être **retenus pour revue par un admin** avant que quoi que ce soit n'atteigne l'upstream.

Le développeur travaille normalement. L'assistant IA raisonne naturellement — les fakes ressemblent à de la vraie infrastructure, pas à des UUID. Rien ne change dans le workflow du développeur.

## Ce qui est anonymisé — exactement ce que vous avez gelé

Lethe ne devine rien au moment du clone. Il n'y a aucune détection automatique sur le chemin de clone.

::: warning La promesse de sécurité, honnêtement
Lethe substitue **uniquement les valeurs présentes dans la table de correspondance gelée du dépôt**, de façon déterministe et cohérente. Tout ce qui n'est **pas** dans la table parvient au développeur **sans modification**.

Construire cette table est un workflow explicite, revu par un humain — et un prérequis avant que la gateway ne protège quoi que ce soit :

1. **Analyser** — Lethe scanne le dépôt upstream et produit des suggestions, groupées par catégorie avec des niveaux de confiance.
2. **Revoir** — un admin coche, décoche, filtre et édite en masse les suggestions dans la console.
3. **Geler** (« freeze ») — les paires réel↔fake approuvées sont verrouillées dans la table de correspondance. À partir de cet instant, chaque clone les applique.

Tant qu'un admin n'a pas gelé de table, les clones passent tels quels. Considérez le workflow analyser → revoir → geler comme une étape de l'onboarding de chaque dépôt.
:::

Voir [Concepts clés](/fr/guide/concepts) pour le modèle complet et [Mapping & suggestions](/admin/mapping) pour le parcours dans la console.

## La thèse fondatrice

::: danger Principe central
**La table de correspondance réel↔fake ne doit JAMAIS toucher la machine qui parle au LLM.**

La table vit sur le serveur de la gateway Lethe. La machine du développeur ne voit jamais que des valeurs fake. Si la table se trouvait sur la machine du développeur, l'outillage LLM qui y tourne pourrait la lire trivialement.
:::

## Une analogie

Pensez à git-crypt, mais inversé : au lieu de chiffrer des secrets qui restent dans le dépôt, Lethe substitue des identifiants d'infrastructure qui quittent le dépôt. Il opère au niveau de la couche transport Git, de manière transparente, sans aucun changement dans l'outillage du développeur.

> Lethe : un git-crypt à l'envers, construit pour l'ère LLM, conçu pour un déploiement sous juridiction non-US.

## Ce que Lethe n'est PAS

Lethe a un périmètre volontairement étroit. Ce n'est **pas** un détecteur de secrets (utilisez gitleaks), **pas** du chiffrement (utilisez git-crypt), **pas** un anonymiseur PII généraliste (utilisez Presidio), et **pas** un mécanisme d'exclusion de fichiers (utilisez `.cursorignore`). Il travaille au niveau texte/pattern — il ne parse jamais les AST des langages. Le tableau comparatif complet se trouve dans [Concepts clés](/fr/guide/concepts#ce-que-lethe-ne-fait-pas).

## Le projet en bref

- Apache 2.0, écrit en Go.
- Livré sous forme d'un **binaire statique unique** (sans CGO) avec la console d'administration Vue 3 embarquée — aucun serveur frontend séparé.
- Pas de télémétrie, pas de phone-home.
- Deux modes de déploiement : mono-tenant (store de mapping fichier, routage par `repos.yaml`) et multi-tenant (plan de gestion adossé à Postgres, avec la console web).
- Installation **depuis les sources** : `go build`, le `Dockerfile` fourni, ou le chart Helm du dépôt. Aucune image de conteneur ni release binaire publiée pour l'instant. Une stack de démo en une commande est disponible via `make demo`. Voir [Installation](/operators/installation).
- À l'exécution, la gateway invoque le binaire `git` du système (l'image de conteneur l'embarque).

## À qui s'adresse cette documentation ?

| Rôle | Ce dont vous avez besoin | Commencez ici |
|------|--------------------------|---------------|
| **Opérateur** — déploie et exploite Lethe | Installation, configuration, bootstrap, déploiement | [/operators/installation](/operators/installation) |
| **Admin** — gère dépôts, membres, mapping via la console | Parcours de la console, onboarding des dépôts, suggestions & gel, revue des pushes | [/admin/overview](/admin/overview) |
| **Développeur** — clone et pousse via Lethe | Connecter git, ce qui change, ce qui ne change pas | [/developer/getting-started](/developer/getting-started) |

## La console d'administration

Le déploiement multi-tenant embarque une console web Vue 3. Les admins y gèrent les dépôts, les membres, les tokens, les suggestions de mapping et la revue des pushes.

![Tableau de bord de la console d'administration](/screenshots/dashboard.png)
