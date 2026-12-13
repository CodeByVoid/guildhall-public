#!/usr/bin/env bash
# Escapes Swift keywords that protoc-gen-connect-swift (v1.2.3) emits unescaped as
# `public static let <keyword> = Connect.MethodSpec(...)` in the Metadata.Methods enum. The generator
# already back-ticks the func names; only this declaration breaks (for example ThreadService.Continue).
# Run by `make gen` after `buf generate` (ADR 0015). Idempotent.
set -euo pipefail
dir="${1:-apple/GuildKit/Sources/GuildKitCore/Gen}"
[[ -d "$dir" ]] || exit 0
keywords='associatedtype|class|deinit|enum|extension|fileprivate|func|import|init|inout|internal|let|open|operator|private|precedencegroup|protocol|public|rethrows|static|struct|subscript|typealias|var|break|case|catch|continue|default|defer|do|else|fallthrough|for|guard|if|in|repeat|return|throw|switch|where|while|as|false|is|nil|self|super|throws|true|try'
shopt -s nullglob
for f in "$dir"/*.connect.swift; do
  sed -E -i.bak "s/(static let )(${keywords})( = Connect\.MethodSpec)/\1\`\2\`\3/" "$f"
  rm -f "$f.bak"
done
