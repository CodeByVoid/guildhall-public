[English](README.md) | [简体中文](README.zh-CN.md) | Français

<img src="design/brand/guild-hall.svg" alt="" width="84" height="84">

# Guild Hall (百工坊)

Un collègue demande à un assistant de programmation de corriger un bug, puis part en réunion. Un test échoue. Sur votre téléphone, vous ouvrez le même fil et ajoutez « Vérifie d’abord le fuseau horaire. Ne change pas le format de date. » À son retour, votre collègue retrouve les modifications, les résultats et vos échanges au même endroit.

Guild Hall est un espace de travail auto-hébergé pour les équipes qui développent des logiciels avec l’aide de l’IA. Un Mac héberge le service central, `guildd`, qui permet de suivre une tâche depuis plusieurs appareils.

## Aperçu développeur et limites actuelles

Cette version préliminaire contient les sources du serveur et des clients, un simulateur local et des tests. Vous pouvez essayer le simulateur avant de connecter un véritable assistant.

- Cette version ne comprend ni installateur, ni application publiée en boutique, ni service hébergé. Les essais sur appareils réels et les tests d’endurance restent à terminer. La traduction des conversations dans les deux sens ne fait pas partie de cette version.
- En production, la connexion et la synchronisation de l’annuaire nécessitent de configurer Feishu. Le serveur cible macOS, avec 8 Go de mémoire comme configuration de référence. L’interface est disponible en anglais et en chinois simplifié.

## Comment tout se connecte

Les clients ne conservent aucune clé IA ni certificat de signature et communiquent uniquement avec votre serveur via Connect RPC (`/rpc/`) et un flux WebSocket multiplexé (`/stream`). `guildd` n'appelle jamais directement les API des modèles : il pilote des exécuteurs locaux sur le serveur.

```text
Clients (Web/H5, macOS, iOS/iPadOS, Android, Windows, écran mural)
  │  Connect RPC (/rpc/) + WebSocket (/stream)
  ▼
Serveur auto-hébergé (macOS, écoute locale derrière un réseau privé comme Tailscale)
  ├─ guildd (Go + SQLite) ──> Hermes, Claude Code, Codex, ACP + MCP local
  ├─ guild-buildd + guild-shim ──> 1 créneau local (+ nœuds distants / runners cloud)
  └─ guild-signer ──> signature isolée via socket Unix (disque RAM et trousseau éphémères)
```

## Fonctionnalités clés

- **Reprendre le fil.** Suivez une tâche et ajoutez des précisions. Les verrous de branche coordonnent les modifications. Les fils privés sont réservés à leur auteur. L’écran d’équipe affiche les activités partagées.
- **Planifier les compilations.** Le serveur lance une seule compilation locale à la fois. Les tâches lourdes peuvent attendre un créneau plus calme ou être confiées à une machine de compilation configurée à cet effet.
- **Vérifier avant de réessayer.** Si une panne laisse planer un doute sur l’envoi d’un message ou un push Git, la demande reste en attente de vérification humaine. Un processus distinct assure la signature des versions.
- **Suivre l’usage et les décisions.** Les administrateurs peuvent configurer les comptes des fournisseurs, fixer des plafonds de dépenses facultatifs et consulter le journal d’audit.

## Démarrage rapide (`fakehub` local)

Requiert les versions d'outils fixées dans `.mise.toml` (Go `1.26.5`, Buf `1.69.0`, `golangci-lint`, Node `24.16.0`, `pnpm` `11.5.0`). Depuis la racine du dépôt :

```bash
mise install
mise exec -- make gen
mise exec -- ./tools/fakehub --scenario busy-thread --quiet
```

Dans un second terminal, vérifiez que le serveur simulé répond (aucun compte externe ni clé API requis) :

```bash
curl -fsS http://127.0.0.1:8480/healthz
# Sortie attendue : {"status":"ok","boot_id":"...","version":"0.1.0-fakehub"}
```

Lancez `./tools/fakehub --list-scenarios` pour lister les 24 scénarios intégrés. Pour lancer les tests automatisés :

```bash
mise exec -- make lint test  # backend Go, contrats, jetons de design et i18n
mise exec -- pnpm -C web test  # suite Vitest Web / H5 (après `pnpm -C web install`)
```

## Structure du dépôt

- `backend/` — `guildd`, `guild-buildd`, `guild-shim`, `guild-signer`, `guild-winagent`, `guildctl` et `fakehub` (Go + SQLite).
- `contracts/` — contrats Protobuf/Buf et jeux d'essai de conformité multiplateforme.
- `web/` — application H5 statique Svelte 5 / SvelteKit et écran mural web (`/app/`, `/wall/`).
- `apple/`, `android/`, `windows/` — clients natifs SwiftUI (`GuildKit` + macOS/iOS/tvOS), Kotlin/Compose et .NET 8/WinUI 3.
- `design/`, `i18n/`, `tools/` — jetons/icônes partagés, catalogues `en`/`zh-Hans` et outils locaux de test.

## Confidentialité et mentions tierces

Même en auto-hébergement, des données peuvent quitter votre réseau. Selon les intégrations activées, les prestataires peuvent recevoir des consignes, des extraits de code, des journaux, des données sur les membres, des sauvegardes ou des fichiers de distribution. Vérifiez que vous êtes autorisé à traiter et à transmettre ces données. Consultez le droit applicable et les conditions de chaque fournisseur concernant la conservation des données, le travail en équipe et les usages commerciaux.

Faites relire les résultats de l’IA avant toute fusion, publication ou décision. Ce document ne constitue ni un avis juridique, ni une certification de conformité, ni une garantie de sécurité. Les noms et marques cités appartiennent à leurs titulaires respectifs. Leur mention décrit la compatibilité des outils et n’implique aucune approbation de leur part.

## Licence

Sauf indication contraire, le code source et la documentation de Guild Hall sont distribués sous [licence Apache 2.0](LICENSE). Les composants tiers conservent leurs licences et mentions respectives.
