// Package releasegate implements Guild Hall's accessibility and localization
// release QA checklist gate: bilingual (`en` and `zh-Hans`) screenshot coverage
// per page, human assistive-technology sign-offs (VoiceOver, TalkBack, Narrator),
// WCAG 2.1 >= 4.5:1 design-token contrast validation over `design/tokens.json`,
// and upload-job dispatch gating (`checklist_incomplete`).
//
// Component: C17 release / C12 buildq / releasegate
// Spec: Master Plan Part 23.16 [PROP-A16], Part 20.0 R22; Dev Plan §14.2, §22 WP-516.
// Built by: WP-516.
package releasegate
