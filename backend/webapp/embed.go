package webapp

import (
	"embed"
	"io/fs"
)

// embeddedAssets holds the static SvelteKit output under assets/.
// A minimal placeholder assets/index.html is checked into git so `go test ./webapp/...`
// and `go build ./...` always succeed on a fresh checkout before `pnpm -C web build`.
// Release/compile builds populate assets/ via `web/scripts/sync-webapp.mjs` (ADR 0270).
//
//go:embed all:assets
var embeddedAssets embed.FS

// EmbeddedFS returns the sub-filesystem rooted at assets/ containing index.html and _app/.
func EmbeddedFS() fs.FS {
	sub, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		// Unreachable because assets/ is embedded at compile time via //go:embed.
		panic("webapp: embedded assets subtree missing: " + err.Error())
	}
	return sub
}
