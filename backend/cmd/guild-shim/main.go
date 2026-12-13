// Command guild-shim is the Guild Hall command interceptor symlink multiplexer
// (Master Plan 12.1–12.2, Part 20 C14; Dev Plan §4.4, WP-022, WP-113).
//
// Symlinks for every Master Plan 12.2 / C14 tool (`xcodebuild`, `xcrun`, `swift`, `gradle`,
// `gradlew`, `dotnet`, `msbuild`, `go`, `cargo`, `npm`, `pnpm`, `yarn`, `npx`, `pytest`,
// `python`, `python3`, `make`, `tsc`, `flutter`, `bazel`, `cmake`, `emulator`, `adb`, `guild`,
// and light linters) point to this single binary. Passthrough commands run the real toolchain
// binary directly; light checks run inline under profile-capped concurrency (`limits.Caps`),
// `taskpolicy -b` on macOS, and a 60 s hard cap; build jobs submit to guildd using
// GUILDHALL_TURN_TOKEN, stream output, exit 75 with `guild build wait <job_id>` on executor
// deadline, exit 69 if guildd is unreachable, and provide `guild build wait|status|cancel|logs`.
package main

import (
	"context"
	"os"
)

func main() {
	os.Exit(runShim(context.Background(), os.Args, os.Stdin, os.Stdout, os.Stderr))
}
