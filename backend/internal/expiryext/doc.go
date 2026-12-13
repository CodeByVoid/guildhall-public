// Package expiryext implements Guild Hall's WP-502 [PROP-A2] extended expiry and renewal monitor,
// extending SQLite `credential_expiries` beyond devinfo credentials to track Apple and Google
// developer memberships (from confirmed `developer_account` rows), domains, Tailscale node key
// expiries, GitHub App private key ages, Feishu app secret rotation dates, and Windows code-signing
// certificates.
//
// Component: C20 / C24 / C17 extended expiry monitor (`expiryext`)
// Spec: Master Plan Part 23.2 [PROP-A2], Part 20.0 (R12, R22, R32, R45); Dev Plan §22.8 WP-502; ADR 0440.
// Package boundaries (AGENTS.md §4): ALL expiry alerts go through `alerts.Service.Raise` (`signing_expiry`);
// never writes directly to SQLite table `alert`, never reads `role_grant` or `hub_setting` directly,
// never calls `os.RemoveAll`, and never sends direct Feishu notifications.
package expiryext
