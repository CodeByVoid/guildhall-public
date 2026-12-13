// Command loadtest drives a 10-member Guild Hall concurrent workload against an in-process
// real Guild Hall stack (store, stream.Hub, api.Server, relay.Service, turns.Scheduler,
// buildq.Queue, ExclusiveWindowController, mempressure.Guard, audit.Log, and Hermes /
// Claude Code / Codex / ACP adapters) or a target hub URL, enforcing Master Plan Part 21.4–21.5
// and Dev Plan §18.3 / §19.11 acceptance budgets across both `lean` (8 GB baseline) and
// `standard` (16 GB) profiles.
//
// Spec: Master Plan Part 21.4–21.5, 5.2; Dev Plan §18.3, §18.6, §19.11; built by WP-034,
// WP-170, and WP-171 (Dev Plan §22).
package main
