# web/

Guild Hall H5 app and web TV wall (Svelte 5 + SvelteKit static adapter + Vite + Connect-ES);
the built static bundle (`web/build/`) is embedded into `guildd` at `/app/` (WP-162).

Spec: Dev Plan §11, §12.4, §14.2, §14.3, §18.1; Master Plan Part 20 C32; WP-160.

## Layout

- `src/lib/net/`: Connect-ES RPC client (`createGuildClient`), canonical ADR 0013 error parser,
  UUIDv7/ULID helpers, WebSocket `StreamClient` (`guildhall.v1`, binary protobuf, gap/resync,
  ping/pong, 1s–30s backoff), and `AuthClient` (Feishu H5 JSSDK + browser PKCE OAuth + single-flight
  refresh rotation + loopback FakeHub helper).
- `src/lib/state/`: Pure deterministic reducers for all 9 stream topics (`reducers/`) matching all
  14 `contracts/conformance/*.json` fixtures, plus reactive Svelte stores (`hubStatusStore`,
  `authStore`, `createTopicStore`).
- `src/lib/l10n/`: Reactive `en` / `zh-Hans` wrapper over generated `gen/messages.ts` (R22).
- `src/lib/tokens/`: Theme store (`system`/`light`/`dark`) and icon helpers over generated
  `tokens.css`, `icons.svg`, and `icons.ts`.
- `src/lib/components/`: `AppShell`, `HubStatusIndicator` (R48), `WindowedList` (virtualized
  10,000+ rows), `PrivacyNoticeGate` (R38), `SignInPage` (P01), and `Icon`.
- `src/routes/`: Static SPA shell (`+layout.svelte`, `+page.svelte`, `/signin`, `/auth/callback`,
  `/auth/reauth`).

## Commands

```bash
mise exec -- pnpm -C web test    # Vitest conformance (14 fixtures) + net/l10n/stores/UI tests
mise exec -- pnpm -C web check   # svelte-kit sync + svelte-check
mise exec -- pnpm -C web tsc     # svelte-kit sync + tsc --noEmit
mise exec -- pnpm -C web build   # static SPA build + <= 200 KiB shell gzip budget check
```
