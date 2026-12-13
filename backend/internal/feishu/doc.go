// Package feishu implements the Guild Hall Feishu connector (component C25):
//   - Long-connection WebSocket event consumer with exponential reconnect back-off (1 s -> 60 s),
//     24-hour event-ID deduplication, bot topic message relay as the mapped Feishu member, and
//     interactive card callback handling.
//   - Bilingual interactive card templates in en and zh-Hans (R22) including V6 alert cards
//     (`alert.card`), invite cards, on-duty/handover/ownership/two-person/solo-delay notices,
//     release sign-off notices ("Sign off release" / "签核发布", never "Approve" in Guild Hall),
//     red-line approvals waiting ("Open in Feishu"), thread status, run, build result (routing +
//     "Signed with"/"Unsigned"), brief, report, interrupted, and credential expiry cards.
//   - Per-card in-place update throttler (<= 1 update per 3 s, coalescing intermediate updates and
//     never dropping terminal state updates).
//   - Global per-API-family token-bucket rate limiter (im, card, approval, contacts, bitable, doc).
//   - Output filter executed before every outbound message/card/approval send (API keys, Bearer
//     tokens, PEM private keys, age identities, signing CLI flags, internal hosts/IPs, and
//     registered signer secret value hashes) with exported FilterText for WP-186 crash reports.
//   - Feishu Approvals client & watcher routing red-line approvals to executive holders and release
//     approvals to release_manager holders, firing OnApprovalResolved when decided.
//   - Outbox executor wiring for feishu.message.post (incl. V6 notice=1 non-blocking intents),
//     feishu.card.update, and feishu.approval.request.
//
// Spec: Master Plan 15.8, Part 20 C25 & C34; Dev Plan §13, §3.4 `feishu`, §16.9, §21.8, §22 WP-110.
package feishu
