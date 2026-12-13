package backlog

import (
	"fmt"
	"strings"
)

// base62Alphabet uses ASCII-ordered digits ('0' < '9' < 'A' < 'Z' < 'a' < 'z') so standard
// SQLite `ORDER BY sort_key ASC` and Go string comparison `<` agree identically.
//
// Invariant: generated keys NEVER end in '0', guaranteeing an open interval between any two
// generated keys a < b (so SortKeyBetween always succeeds without rebalancing).
const (
	base62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	base62Len      = len(base62Alphabet) // 62
	base62Mid      = 31                  // 'V'
	base62Max      = base62Len - 1       // 61 ('z')
)

var base62Index = func() [128]int {
	var tbl [128]int
	for i := range tbl {
		tbl[i] = -1
	}
	for i := 0; i < len(base62Alphabet); i++ {
		tbl[base62Alphabet[i]] = i
	}
	return tbl
}()

func digitOf(b byte) (int, bool) {
	if int(b) >= len(base62Index) {
		return -1, false
	}
	idx := base62Index[b]
	return idx, idx >= 0
}

func isValidSortKey(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if _, ok := digitOf(s[i]); !ok {
			return false
		}
	}
	return true
}

// SortKeyInitial returns the midpoint key for the first card inserted into an empty column.
func SortKeyInitial() string {
	return string(base62Alphabet[base62Mid]) // "V"
}

// SortKeyAfter computes a valid base-62 sort key strictly greater than prev (`prev < res`).
// Sequential appends grow slowly: 30 single-char steps ('W'..'z'), then 61 two-char steps ('z1'..'zz'), etc.
func SortKeyAfter(prev string) string {
	if prev == "" {
		return SortKeyInitial()
	}
	if !isValidSortKey(prev) {
		return prev + string(base62Alphabet[base62Mid])
	}
	// If the first character isn't already at max, incrementing the last character (or first
	// incrementable position) keeps keys compact. Walk from left to find a clean step that
	// preserves prev < out without trailing '0'.
	// Stepping the leading position when len==1 gives W, X, Y, ..., z before growing to length 2.
	if len(prev) == 1 {
		d, _ := digitOf(prev[0])
		if d < base62Max {
			return string(base62Alphabet[d+1])
		}
		return "z1"
	}
	// For multi-char keys, increment the last digit if < 'z'; otherwise append '1'.
	lastIdx := len(prev) - 1
	d, _ := digitOf(prev[lastIdx])
	if d < base62Max {
		return prev[:lastIdx] + string(base62Alphabet[d+1])
	}
	return prev + "1"
}

// SortKeyBefore computes a valid base-62 sort key strictly less than next (`res < next`).
// Returns ("", false) only if next is an all-'0' legacy string with no base-62 predecessor.
func SortKeyBefore(next string) (string, bool) {
	if next == "" {
		return SortKeyInitial(), true
	}
	if !isValidSortKey(next) {
		return "", false
	}
	for i := 0; i < len(next); i++ {
		d, _ := digitOf(next[i])
		if d == 0 {
			continue
		}
		if d > 1 {
			return next[:i] + string(base62Alphabet[d-1]), true
		}
		// d == 1: emit '0' at position i (strictly < '1') followed by midpoint 'V'.
		return next[:i] + "0" + string(base62Alphabet[base62Mid]), true
	}
	// All zeros (cannot happen for keys produced by this package, triggers rebalance if imported).
	return "", false
}

// SortKeyBetween computes a valid base-62 sort key strictly between prev and next:
//   - prev == "" && next == "" -> SortKeyInitial()
//   - prev == "" && next != "" -> SortKeyBefore(next)
//   - prev != "" && next == "" -> SortKeyAfter(prev)
//   - prev != "" && next != "" -> key with prev < key < next
//
// Returns ("", false) when prev >= next or when legacy/non-canonical keys leave no base-62 room
// (callers then invoke RebalanceSortKeys on the column).
func SortKeyBetween(prev, next string) (string, bool) {
	switch {
	case prev == "" && next == "":
		return SortKeyInitial(), true
	case prev == "":
		return SortKeyBefore(next)
	case next == "":
		return SortKeyAfter(prev), true
	}
	if prev >= next {
		return "", false
	}
	if !isValidSortKey(prev) || !isValidSortKey(next) {
		return "", false
	}

	var out strings.Builder
	for i := 0; ; i++ {
		da := 0
		if i < len(prev) {
			da, _ = digitOf(prev[i])
		}
		if i >= len(next) {
			// Reached end of next while still equal to prev -> impossible when prev < next unless
			// next is a prefix of prev (which violates prev < next). Still guard cleanly.
			return "", false
		}
		db, _ := digitOf(next[i])

		if da == db {
			out.WriteByte(base62Alphabet[da])
			// If we have reached the end of next with all equal digits (e.g. prev="a", next="a0"),
			// there is no base-62 key strictly between prev and next.
			if i+1 == len(next) {
				return "", false
			}
			continue
		}

		// Since prev < next and all previous digits were equal, da < db is guaranteed here.
		if db-da > 1 {
			mid := (da + db) / 2
			out.WriteByte(base62Alphabet[mid])
			cand := out.String()
			if cand > prev && cand < next {
				return cand, true
			}
			return "", false
		}

		// Adjacent digits (db == da + 1): emit da so output is now strictly < next regardless of suffix.
		out.WriteByte(base62Alphabet[da])
		// Now choose the shortest suffix making output strictly > prev (and never ending in '0').
		for j := i + 1; ; j++ {
			if j >= len(prev) {
				out.WriteByte(base62Alphabet[base62Mid])
				cand := out.String()
				if cand > prev && cand < next {
					return cand, true
				}
				return "", false
			}
			dj, _ := digitOf(prev[j])
			if dj < base62Max {
				mid := (dj + base62Len) / 2
				if mid <= dj {
					mid = dj + 1
				}
				if mid > base62Max {
					mid = base62Max
				}
				out.WriteByte(base62Alphabet[mid])
				cand := out.String()
				if cand > prev && cand < next {
					return cand, true
				}
				return "", false
			}
			// prev[j] == 'z': copy 'z' and advance.
			out.WriteByte(base62Alphabet[base62Max])
		}
	}
}

// RebalanceSortKeys generates n evenly spaced, strictly increasing base-62 sort keys (none ending
// in '0') suitable for rebalancing a column after legacy key collisions.
func RebalanceSortKeys(n int) []string {
	if n <= 0 {
		return nil
	}
	out := make([]string, n)
	// Use 4-character base-62 keys in [1 .. 62^4-1] with last digit forced into [1..61] (never '0').
	// Evenly space across 62*62*62*61 > 14 million slots.
	const totalSlots = 62 * 62 * 62 * 61
	step := totalSlots / (n + 1)
	if step < 1 {
		step = 1
	}
	for i := 0; i < n; i++ {
		slot := (i + 1) * step
		if slot >= totalSlots {
			// Fallback for extraordinarily huge columns (>14M cards): monotonic suffix.
			out[i] = fmt.Sprintf("zzz%s1", encodeBase62(uint64(i+1)))
			continue
		}
		d3 := (slot % 61) + 1 // 1..61, never '0'
		rem := slot / 61
		d2 := rem % 62
		rem /= 62
		d1 := rem % 62
		d0 := (rem / 62) % 62
		out[i] = string([]byte{
			base62Alphabet[d0],
			base62Alphabet[d1],
			base62Alphabet[d2],
			base62Alphabet[d3],
		})
	}
	return out
}

func encodeBase62(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [16]byte
	pos := len(buf)
	for v > 0 {
		pos--
		buf[pos] = base62Alphabet[v%uint64(base62Len)]
		v /= uint64(base62Len)
	}
	return string(buf[pos:])
}
