package checklist

import "embed"

// embeddedDefinitions embeds the canonical WP-194 guided checklist YAML definitions
// (kept byte-for-byte in sync with ops/checklists/*.yaml and verified by embed_sync_test.go)
// so standalone `go build -trimpath` guildd binaries start cleanly outside the source tree.
//
//go:embed defaults/*.yaml
var embeddedDefinitions embed.FS
