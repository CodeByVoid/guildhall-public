# `tools/l10n/` — WP-230 Localization Completeness & Placeholder Lint

Spec: Dev Plan §14.3, §22 WP-230 (steps 1–9); Master Plan Part 20 C35, R22, R37, R46, R50, V6-6, Q6; ADR 0445.

## Usage

```bash
# Audit the repository root (exits 0 on pass, non-zero on any finding)
tools/l10n/l10n-complete

# Emit machine-readable JSON summary
tools/l10n/l10n-complete --json

# Audit an alternate checkout or test fixture directory
tools/l10n/l10n-complete --root /path/to/repo
```

## Checks Performed

1. **Master catalog parity & ICU syntax (`i18n/messages/{en,zh-Hans}.yaml`)**:
   - Exact key parity between `en.yaml` and `zh-Hans.yaml`, non-empty values, valid stable dotted keys, zero duplicate keys, and zero `zh-CN` files or references (R22).
   - Valid ICU MessageFormat syntax and identical placeholder names, kinds, and `select` case keys in both locales.
   - Presence of all mandatory v6 key families (`hub.status.*`, `hub.profile.*`, `turn.wait.*`, `job.wait.*`, `window.banner.*`, `admin.window.*`, `wall.*`, `budget.unlimited`, `privacy.*`, `diagnostics.*`, `admin.emergency.*`, `alert.kind.*`, `admin.cloud.*`, `signing.*`, `devaccounts.*`, `checklist.*`, `setup.*`, `feishu.card.*`).
2. **Literal clock-time lint (V6-6, R13, R37)**:
   - Fails if any catalog entry under `turn.wait.*`, `job.wait.*`, `hub.window.*`, `hub.status.*`, `wall.footer.*`, `window.*`, `admin.window.*`, or `schedule.window.*` contains any literal `HH:MM` clock time, or if any catalog value anywhere contains `01:00` or `05:00`.
   - Scans non-test source files across `apple/`, `android/`, `web/src/`, `windows/`, and `backend/internal/feishu/` and fails if any user-visible string literal contains `01:00` or `05:00`, or embeds any `HH:MM` clock time in a window, heavy-job, coding-turn, or wall-footer string.
3. **Glossary lint (`i18n/glossary.yaml`, WP-230 step 4)**:
   - Enforces presence of all 13 mandatory v6 glossary terms (`super_admin`, `owner designation`, `on-duty`, `handover`, `alert inbox`, `emergency action`, `archive remote`, `backup target`, `cloud runner`, `developer account`, `Windows signing provider`, `8 GB baseline`, `E level`) with `en`, `zh-Hans`, and `zh_forbidden` synonyms.
   - Rejects forbidden English/Chinese synonyms and enforces canonical `en` ↔ `zh-Hans` pairing across the entire catalog.
4. **Budget null / Unlimited invariant (Q6, WP-199, R50)**:
   - Verifies `budget.unlimited` is `"Unlimited"` (`en`) / `"不限"` (`zh-Hans`).
   - Rejects unconditional/default budget warning, alert, banner, wait, or stop keys (`budget.warn*`, `budget.banner*`, `budget.wait*`, `budget.stop*`, `budget.alert*`, `budget.default*`) across catalogs and client supplementary copy tables.
5. **Cross-client & Feishu template completeness**:
   - **Apple (`apple/`)**: verifies every `GuildL10n` key exists in the master catalog, every `MacL10n` key exists in the master catalog or `MacL10n.swift` supplement, and checks bilingual parity & positional format specs across the supplement.
   - **Android (`android/`)**: verifies every `L10nR.*` reference resolves in the master catalog, checks `values/strings.xml` ↔ `values-b+zh+Hans/strings.xml` parity & format specifiers, rejects `values-zh-rCN`, and verifies every app `R.string`/`R.plurals` reference exists.
   - **Web (`web/`)**: verifies every `translate()` / `$t()` / `formatMessage()` reference resolves in the master catalog and checks `en` ↔ `'zh-Hans'` key and placeholder parity in `copy.ts`, `copyP2P3.ts`, and `wall/copy.ts`.
   - **Windows (`windows/`)**: verifies every `L10n.Format()` reference resolves in the master catalog and checks any hand-authored `en`/`zh-Hans` `.resw` files (rejecting `zh-CN`).
   - **Feishu (`backend/internal/feishu/`)**: AST-parses `cardStringsEN` ↔ `cardStringsZhHans` in `i18n.go` for parity, non-empty values, `{placeholder}` parity, and zero hardcoded window times, and checks every `msg(locale, "key")` call resolves.
6. **Privacy notice v1 bilingual verification (`backend/internal/privacy/types.go`, WP-230 step 6)**:
   - Verifies `DefaultNoticeV1TextEN` and `DefaultNoticeV1TextZH` both meet minimum rune length, carry identical `{days}` placeholders, and contain no `zh-CN` or literal `01:00`/`05:00`.
