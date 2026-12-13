// Package membercli implements Guild Hall's WP-504 [PROP-A4] member onboarding and offboarding
// CLI backend (`guildctl member add|remove <feishu-id>`).
//
// Per Master Plan Part 23.4 (V6), provisioning, deactivation, and handovers are core (WP-181, WP-183);
// this package invokes the same RPC ports (`ProvisionMember`, `DeactivateMember`, `GetHandover`) and
// adds Tailscale ACL tag diffs (`tag:guildhall-member`), GitHub org/team command plans, devinfo
// age recipient change PRs with `sops updatekeys` plans, secret rotation lists for everything the
// departing member could read, and bilingual checklist cards.
//
// Component: C7 / C17 / C34 member lifecycle CLI backend (`membercli`)
// Spec: Master Plan Part 23.4 [PROP-A4], Part 22.18 (recipients), Part 20.0 (R22, R29, R31);
// Dev Plan §22.8 WP-504; ADR 0440.
// Package boundaries (AGENTS.md §4): never writes directly to SQLite table `alert`, never reads
// `role_grant` or `hub_setting` directly, never calls `os.RemoveAll`, and never sends direct Feishu alerts.
package membercli
