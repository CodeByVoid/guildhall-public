// Package notify implements component C1 (`notify`): device push token registry,
// isolated key loading via guild-signer, pure-Go APNs HTTP/2 (ES256) and FCM HTTP v1 (RS256)
// senders, §7.7 event routing with D2 private-thread lock-screen redaction and P15 focus hold,
// and V6 on-duty alert push delivery implementing alerts.PushSender.
//
// Spec: Master Plan Part 20 C1, C24, C35, Part 22 (`apple/apns/`, `android/firebase/`);
// Dev Plan §7.7, §9.2, §10.2, §22 (WP-223).
// Built by WP-223.
package notify
