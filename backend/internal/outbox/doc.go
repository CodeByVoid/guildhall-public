// Package outbox implements Guild Hall's durable external side-effect outbox (Master Plan Part 20
// C19, 7.6, 11.3; Dev Plan §0.2 items 10 & 21, §3.4, §16.4; built by WP-109).
//
// Core invariant: external side effects are written as Planned rows in SQLite inside the caller's
// transaction before any remote call starts, and are NEVER automatically replayed after a crash.
// Any row found in Executing on startup transitions to Uncertain via RecoverExecuting (plugged into
// recovery.Runner at StepOutboxUncertain) and waits for explicit human resolution via
// ResolveSideEffect (CheckAndMarkDone, RunAgain, or Discard).
package outbox
