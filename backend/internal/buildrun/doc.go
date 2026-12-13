// Package buildrun implements build job execution, toolchain resolution, and WP-120 / WP-193
// signer integration (pre-Preparing developer_account gate, build counter allocation, Apple
// temporary keychain + readonly fastlane match, Android RAM-disk signing.properties, Windows
// WindowsSigner delegation, and redactor-socket log scrubbing) shared by guild-buildd on the hub.
//
// Spec: Master Plan Part 20 C13 & C17, Part 22; Dev Plan §4.4–§4.5, §21.7–§21.8; built by WP-022, WP-113, WP-120 (Dev Plan §22).
package buildrun
