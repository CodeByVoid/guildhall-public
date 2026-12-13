# design/

Design tokens, icons, platform generators and token linter for Guild Hall.

Spec: Dev Plan §14.2; Master Plan 15.1; ADR 0060 (`docs/decisions/0060-design-tokens-and-icons.md`); built by WP-011.

## Contents

- `tokens.json` — single source of truth for light and dark colour palettes (WCAG AA ≥ 4.5:1), desktop and mobile typography scales, 4 px spacing grid, corner radii (`card` 10, `button` 7, `tag` 5), elevation shadows and motion durations.
- `icons/icons.json` + `icons/*.svg` — 24×24 monochrome stroke SVG icon set covering navigation, threads, build queue, hub status, alerts, admin, signing, storage, walls, privacy and diagnostics, with Apple SF Symbol mappings.
- `gen/` — standalone zero-dependency Go 1.26 module (`github.com/CodeByVoid/guildhall/design/gen`):
  - `go run .` emits all four git-ignored platform token & icon targets:
    - Apple: `apple/GuildKit/Sources/GuildKitDesign/Gen/{Tokens.swift,Icons.swift,Icons.xcassets/}`
    - Android: `android/core/designsystem/build/generated/{tokens/Tokens.kt,tokens/Icons.kt,res/drawable/ic_gh_*.xml}`
    - Windows: `windows/src/GuildHall.Design/Gen/{Tokens.xaml,Icons.xaml}`
    - Web: `web/src/lib/tokens/{tokens.css,icons.svg,icons.ts}`
  - `go run ./lint` scans client source files (`.swift`, `.kt`, `.xaml`, `.cs`, `.ts`, `.tsx`, `.svelte`, `.css`, excluding generated outputs) and fails if a file hardcodes a hex colour, font point size or corner radius defined in `tokens.json`.

## Commands

```sh
make gen   # regenerate contracts, design tokens and icon assets
make lint  # vet backend + design/gen, run buf lint and design/gen/lint
make test  # run backend and design/gen unit + acceptance tests with -race
```
