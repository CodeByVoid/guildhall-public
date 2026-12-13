// Command lint scans client source files (Swift, Kotlin, XAML, C#, TypeScript,
// Svelte, CSS) and fails when a handwritten file hardcodes a hex colour, font
// point size or corner radius that exists as a token in design/tokens.json.
//
// Component: Shared design assets (Dev Plan §14.2; WP-011; ADR 0060).
// Built by: WP-011.
package main
