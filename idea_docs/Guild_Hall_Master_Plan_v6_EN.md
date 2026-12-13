# Guild Hall resource limits

Extract of the v6 limits used by the automated consistency tests.

### 21.5 Concurrency caps by profile

| Limit | 8 GB baseline (`lean`) | 16 GB (`standard`) | 24 GB+ (`plus`) |
|---|---|---|---|
| Turns per thread | 1 | 1 | 1 |
| Concurrent Hermes runs (all profiles) | 6 | 8 | 12 |
| Live Hermes processes | 2 | 4 | 6 |
| Live Claude Code processes | 1 | 4 | 6 |
| Live Codex app-server processes | 1 | 2 | 3 |
| **[V6]** Live ACP processes | 1, sharing the second slot with Codex (Codex + ACP ≤ 1) | 2 | 3 |
| Live coding executor processes, total | 2 | 6 | 8 |
| Total concurrent agent turns | 6 | 10 | 14 |
| Concurrent reporter runs | 1 | 2 | 3 |
| Light inline checks at once | 1 | 2 | 3 |
| Idle executor stop after | 2 min | 5 min | 10 min |
| Build jobs at once | 1 | 1 | 1 |
| Gradle heap (`-Xmx`) | 1.5 GB, workers.max=2, Kotlin compiler in-process, no daemon kept | 3 GB | 4 GB |
| xcodebuild `-jobs` | 4 | all cores | all cores |
| Simulators/emulators at once on the hub | 0 except in exclusive window (1) | 1 | 1 |
| Windows VM on the hub | never | yes, 4 GB RAM | yes, 6 GB RAM |

### 21.11 Disk budget and retention, disk-small (256 GB, about 225 GB usable)

| Item | disk-small | disk-normal (v4) |
|---|---|---|
| Job logs in full | 14 days | 30 days |
| Artifacts of non-release builds | 3 days | 7 days |
| DerivedData of a worktree | deleted when the worktree is idle 2 days | 5 days |
| Gradle caches | capped 8 GB | 15 GB |
| Release archives | kept forever, moved to the offsite target after 30 days | kept per v4 Part 12.5 |
| Active worktrees | cap 12; the 13th waits with "Hub disk is small · close a thread's worktree or wait" **[DC]** | no cap |
| Offsite backup | required: `guildctl verify` fails without an enabled backup target | **[V6]** backup targets configured in P18 › Storage, archive and backups (Part 11.7, V6-8) |

