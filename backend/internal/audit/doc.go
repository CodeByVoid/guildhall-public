// Package audit: Append-only SHA-256 hash-chained audit log, RFC 8785 canonical JSON encoder,
// secret redactor, daily JSONL segment files ($GH/audit/YYYY/MM/DD.jsonl) and chain verifier.
//
// Spec: Master Plan Part 20 C11; Dev Plan §3.4 (`audit`), §3.15, §16.11, §22 WP-018.
package audit
