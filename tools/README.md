# tools/

Developer tools: fake hub, load tester, stream recorder, ballast, Mac mini sync.

Spec: Dev Plan §18.2, §19.11; WP-024, WP-034.

- `conformance-gen`: regenerates deterministic stream conformance fixtures under `contracts/conformance/` via `backend/cmd/conformance-gen` (WP-010, ADR 0055).
- `mini-sync.sh`: keeps `~/Developer/Guild_hall` on the Mac mini in step with this checkout through GitHub (ADR 0003).
