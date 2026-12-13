// Command i18n-gen lints the Guild Hall bilingual translation catalogs and
// glossary, and deterministically generates localization assets for Apple
// (.xcstrings), Android (strings.xml with plurals), Windows (.resw + C#
// formatters), and Web (precompiled TypeScript message functions).
//
// Component: C35 (Shared client contract layer — Translations)
// Spec: Dev Plan §2.8, §14.3, §16.11, WP-012; Master Plan Part 20 C35, R13, R22, R37, R46, R50.
// Built by: WP-012 (extended by WP-230).
package main
