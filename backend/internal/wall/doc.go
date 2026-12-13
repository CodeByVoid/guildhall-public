// Package wall implements the TV wall aggregation backend, pairing store, per-device mode
// projection, rate-limited stream publisher, and Wall/Admin RPC handlers (Master Plan Part 20
// C33, Part 21, R51; Dev Plan §3.4 `wall`, §12.5, §12.12–§12.13; built by WP-304 and WP-320).
//
// Core invariants:
//   - D2 private-thread hard barrier: every SQL query filters `visibility = 'shared'` before rows
//     enter Go memory; no wall snapshot, stream event, or preview in any mode ever contains a
//     private thread ID, title, or message text.
//   - V6 Q24 / R51 full-mode default: newly paired wall devices default to `mode = "full"` and
//     `ambient_start = "19:00"` (hub local time); `summary` and `ambient` are per-device options.
//   - 8 GB baseline (`lean`) rule: hub-local wall pairing or `/wall/` access is refused with
//     canonical `failed_precondition/wall_on_hub` carrying guidance metadata (`wall.pair.onHub`
//     and the hub's web wall URL); on `standard` (16 GB) and `plus` (24 GB+) hubs (`Caps.WallOnHub`)
//     it is allowed.
//   - Dynamic exclusive window footer: window times come exclusively from `settings.Get[settings.ExclusiveWindow]`
//     formatted with `{start}` / `{end}` placeholders, and cloud routes are formatted `cloud: <runner name>`.
//   - C34 output filter: every text line and build log tail passes through `feishu.OutputFilter`
//     before leaving guildd.
package wall
