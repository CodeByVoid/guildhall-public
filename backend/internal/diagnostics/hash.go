package diagnostics

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

var (
	// Leading frame index such as "0   GuildHall..." or "#0 0x104a...".
	reFrameIndex = regexp.MustCompile(`^(?:#\d+|\d+)\s+`)

	// Hex instruction offset immediately following a symbol name or closing paren (e.g. "Func+0x24" or "Func() + 0x12a0").
	reSymbolHexOffset = regexp.MustCompile(`([A-Za-z0-9_)\]>])\s*\+\s*0[xX][0-9a-fA-F]+\b`)

	// Decimal instruction offset following a symbol name (e.g. "SessionActor.refresh() + 128"),
	// intentionally NOT matching "<addr> + 176448" so unsymbolicated Apple image offsets stay distinct.
	reSymbolDecOffset = regexp.MustCompile(`([A-Za-z0-9_)\]])\s*\+\s*\d+\b`)

	// Memory addresses / volatile hex pointers (e.g. 0x0000000104a2b140, 0x7ff712345678).
	reHexAddress = regexp.MustCompile(`\b0[xX][0-9a-fA-F]+\b`)

	// Java/Kotlin object instance hash tags such as "Object@4a3b2c1d".
	reObjHashTag = regexp.MustCompile(`@[0-9a-fA-F]{6,}\b`)

	// Volatile thread/goroutine numeric identifiers.
	reGoroutineID = regexp.MustCompile(`\bgoroutine\s+\d+\b`)
	reThreadID    = regexp.MustCompile(`\b(Thread|tid)\s*[=:]?\s*\d+\b`)

	// Runs of horizontal whitespace.
	reMultiSpace = regexp.MustCompile(`[ \t]+`)
)

// NormalizeStackFrames extracts and normalizes up to maxFrames non-empty frames from stack.
// Volatile memory addresses, hex offsets, post-symbol instruction offsets, object instance
// hashes, and thread/goroutine IDs are normalized so identical crashes group deterministically.
func NormalizeStackFrames(stack string, maxFrames int) []string {
	if maxFrames <= 0 {
		maxFrames = MaxStackFramesHashed
	}
	rawLines := strings.Split(strings.ReplaceAll(stack, "\r\n", "\n"), "\n")
	frames := make([]string, 0, maxFrames)
	for _, line := range rawLines {
		norm := normalizeFrame(line)
		if norm == "" {
			continue
		}
		frames = append(frames, norm)
		if len(frames) >= maxFrames {
			break
		}
	}
	return frames
}

// ComputeStackHash computes the deterministic 64-char lowercase hex SHA-256 of the normalized
// top 10 stack frames (WP-186, Dev Plan §3.4, Master Plan R39).
func ComputeStackHash(stack string) string {
	frames := NormalizeStackFrames(stack, MaxStackFramesHashed)
	sum := sha256.Sum256([]byte(strings.Join(frames, "\n")))
	return hex.EncodeToString(sum[:])
}

func normalizeFrame(line string) string {
	s := strings.TrimSpace(line)
	if s == "" {
		return ""
	}

	// 1. Strip leading numeric frame indices ("0   ...", "#0 ...").
	s = reFrameIndex.ReplaceAllString(s, "")

	// 2. Strip post-symbol hex offsets ("Func+0x24" -> "Func") before masking absolute hex addresses.
	//    Avoid stripping module-relative unsymbolicated offsets like "GuildHall.exe+0x12a0" by only
	//    matching offsets that do not immediately follow a binary extension (.exe/.dll/.so/.dylib).
	s = stripSymbolHexOffsets(s)

	// 3. Mask absolute hex memory addresses ("0x0000000104a2b140" -> "<addr>").
	s = reHexAddress.ReplaceAllString(s, "<addr>")

	// 4. Strip post-symbol decimal offsets ("SessionActor.refresh() + 128" -> "SessionActor.refresh()"),
	//    preserving "<addr> + 176448" on unsymbolicated frames because '>' is excluded from the class.
	s = reSymbolDecOffset.ReplaceAllString(s, "$1")

	// 5. Mask volatile object hash tags and thread/goroutine numeric IDs.
	s = reObjHashTag.ReplaceAllString(s, "@<ptr>")
	s = reGoroutineID.ReplaceAllString(s, "goroutine <id>")
	s = reThreadID.ReplaceAllString(s, "$1 <id>")

	// 6. Collapse repeated whitespace.
	s = reMultiSpace.ReplaceAllString(strings.TrimSpace(s), " ")
	return s
}

func stripSymbolHexOffsets(s string) string {
	if !strings.Contains(s, "+") {
		return s
	}
	locs := reSymbolHexOffset.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var out strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		prefix := strings.ToLower(s[:start+1])
		if strings.HasSuffix(prefix, ".exe") ||
			strings.HasSuffix(prefix, ".dll") ||
			strings.HasSuffix(prefix, ".so") ||
			strings.HasSuffix(prefix, ".dylib") {
			continue
		}
		out.WriteString(s[last : start+1])
		last = end
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}
