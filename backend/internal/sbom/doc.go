// Package sbom implements CycloneDX 1.5 JSON SBOM generation, SPDX licence
// reporting, and OSV-compatible vulnerability matching across Guild Hall's five
// release ecosystems: Go (go.mod), SwiftPM (Package.resolved), Gradle
// (libs.versions.toml), NuGet (.csproj), and npm (pnpm-lock.yaml).
//
// Component: C12 buildq / C17 release / sbom
// Spec: Master Plan Part 23.10 [PROP-A10]; Dev Plan §22 WP-510.
// Built by: WP-510.
package sbom
