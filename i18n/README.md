# i18n/

Translation catalogs (`en`, `zh-Hans`), terminology glossary, linter, and four-platform generators.

Spec: Dev Plan §2.8, §14.3, §16.11; Master Plan Part 20 C35, R13, R22, R37, R46, R50; ADR 0065.
Built by WP-012, extended by WP-230.

## Source files (tracked)

- `messages/en.yaml`, `messages/zh-Hans.yaml` — flat YAML catalogs in ICU MessageFormat (locale id `zh-Hans`, never `zh-CN`, R22).
- `glossary.yaml` — v3/v4/v5/v6 bilingual terminology and forbidden-synonym rules.
- `gen/` — standalone Go module (`i18n/gen/go.mod`) providing `lint` and `generate`.

## Generated outputs (git-ignored, written by `make gen`)

- Apple: `apple/GuildKit/Sources/GuildKitL10n/Gen/Localizable.xcstrings`
- Android: `android/core/l10n/build/generated/res/values/strings.xml`, `values-b+zh+Hans/strings.xml`
- Windows: `windows/src/GuildHall.Core/L10n/Gen/Strings/{en,zh-Hans}/Resources.resw`, `L10n.g.cs`
- Web: `web/src/lib/l10n/gen/messages.ts`

## Rules enforced by `make lint`

- Key parity and non-empty values across `en.yaml` and `zh-Hans.yaml`; duplicate YAML keys fail.
- Stable dot-separated identifier keys only (never English prose).
- Valid ICU MessageFormat syntax and placeholder/select-case parity between `en` and `zh-Hans`.
- Locale id `zh-Hans` only (`zh-CN` files or references fail, R22).
- No hardcoded clock times (`\b0?[0-9]:[0-5][0-9]\b` or `\b[12][0-9]:[0-5][0-9]\b`) under `turn.wait.*`, `job.wait.*`, `hub.window.*`, `hub.status.*`, `wall.footer.*`, `window.*`, or `admin.window.*`, and no literal `01:00` or `05:00` anywhere (R13, R37).
- Glossary term consistency and forbidden-synonym checks.
