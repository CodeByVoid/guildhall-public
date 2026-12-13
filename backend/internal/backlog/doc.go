// Package backlog implements Guild Hall's BacklogService Connect RPC handler, versioned
// backlog_item and board_card storage, lexicographic fractional board ordering, 3-way Feishu Base
// sync reconciliation, and Feishu Base Tables 9–14 outbox mirrors.
//
// Spec: Master Plan Part 4.4, Part 7.7, Part 20 C25 & C34; Dev Plan §2.3 BacklogService,
// §3.4 larkcli/feishu, §13 Feishu surfaces; built by WP-126 (Dev Plan §22).
package backlog
