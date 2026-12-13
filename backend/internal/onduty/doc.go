// Package onduty manages Guild Hall on-duty rosters, weekly 8-week slot materialisation,
// custom slot validation (overlap rejection and gap warnings), timezone-aware handoff detection,
// and current on-duty resolution (GetOnDutyRoster, SaveOnDutyRoster, GetOnDutyNow).
//
// Spec: Master Plan Part 20 C24 & C25, R32; Dev Plan §3.4 & §22 WP-182.
// Package boundaries: reads `member`, owns `on_duty_roster` and `on_duty_slot`, never reads
// `role_grant` or `hub_setting` directly, and never writes to `alert`.
package onduty
