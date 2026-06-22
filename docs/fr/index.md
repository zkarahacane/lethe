---
layout: home

hero:
  name: Lethe
  text: Anonymisez au clone, désanonymisez au push
  tagline: Une gateway Git auto-hébergeable qui substitue à vos identifiants d'infrastructure des fakes plausibles avant que le code n'atteigne un LLM — et les restaure quand vous poussez. Vous décidez exactement de ce qui est anonymisé. Un git-crypt à l'envers pour l'ère LLM, sous votre juridiction.
  image:
    src: /screenshots/dashboard.png
    alt: Tableau de bord de la console d'administration Lethe
  actions:
    - theme: brand
      text: Qu'est-ce que Lethe ?
      link: /fr/guide/introduction
    - theme: alt
      text: Installer
      link: /operators/installation
    - theme: alt
      text: Guide de la console d'admin
      link: /admin/overview

features:
  - title: La table de correspondance ne quitte jamais la gateway
    details: La table réel↔fake vit sur le serveur — jamais sur la machine qui parle au LLM. Les développeurs et leurs assistants IA ne voient jamais que des fakes plausibles et déterministes.
  - title: Vous choisissez ce qui est anonymisé
    details: Analysez un dépôt, passez en revue les identifiants suggérés dans la console — groupés par catégorie, avec niveaux de confiance et actions en masse — puis gelez les paires que vous approuvez. Seules les valeurs gelées sont substituées.
  - title: Proxy Git transparent avec revue des pushes
    details: Pointez votre remote sur Lethe plutôt que sur l'upstream. Clonez et poussez comme d'habitude ; la substitution opère en transit, et les pushes peuvent être retenus pour approbation explicite d'un admin avant d'atteindre le dépôt réel.
  - title: Un seul binaire auto-hébergé
    details: Go pur, sans CGO, sans télémétrie, sans phone-home. Un binaire avec console web embarquée, plus Postgres en mode multi-tenant. Compilez depuis les sources, le Dockerfile fourni ou le chart Helm du dépôt. Apache 2.0.
---

<!-- generated-by: gsd-doc-writer -->

## Comment ça marche

1. **Analyser** — Lethe scanne le dépôt upstream et suggère les identifiants d'infrastructure qu'il y trouve : FQDN, adresses IP, namespaces Kubernetes, hostnames, termes personnalisés.
2. **Revoir et geler** — un admin passe en revue les suggestions dans la console et gèle (« freeze ») les paires réel↔fake approuvées dans la table de correspondance (« mapping table ») du dépôt.
3. **Cloner** — les développeurs clonent via la gateway et reçoivent un code où chaque valeur gelée est remplacée par son fake plausible.
4. **Pousser** — la gateway restaure les valeurs réelles et transmet le push vers l'upstream — retenu pour approbation par un admin tant que le dépôt n'a pas gagné la confiance de push.

::: warning La curation d'abord
Lethe substitue exactement ce que vous avez gelé — rien de plus. Une valeur absente de la table de correspondance gelée passe sans modification. Lisez [Concepts clés](/fr/guide/concepts) pour comprendre le modèle avant de vous y fier.
:::

## À qui s'adresse cette documentation ?

| Vous… | Commencez ici |
|-------|---------------|
| **exploitez** Lethe (installation, configuration, déploiement) | [Pour les opérateurs →](/operators/installation) |
| **administrez** une organisation (dépôts, membres, tokens, mapping, revue des pushes) | [Pour les admins →](/admin/overview) |
| **utilisez** Lethe pour cloner et pousser du code | [Pour les développeurs →](/developer/getting-started) |

Vous découvrez le projet ? Lisez d'abord [Qu'est-ce que Lethe ?](/fr/guide/introduction) et [Concepts clés](/fr/guide/concepts).
