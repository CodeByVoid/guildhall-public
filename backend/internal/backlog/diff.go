package backlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// CanonicalJSONBytes marshals v into compact, deterministic JSON with lexicographically sorted
// object keys at every nesting level.
func CanonicalJSONBytes(v any) ([]byte, error) {
	if v == nil {
		return []byte("null"), nil
	}
	norm := normalizeValue(v)
	raw, err := json.Marshal(norm)
	if err != nil {
		return nil, fmt.Errorf("backlog: canonical json: %w", err)
	}
	// Go's json.Marshal sorts map keys lexicographically; re-decoding through json.Number when
	// needed guarantees numeric stability across int/int64/float64 representations.
	return raw, nil
}

// CanonicalJSONString returns the canonical JSON string for v (returns "null" for nil).
func CanonicalJSONString(v any) string {
	b, err := CanonicalJSONBytes(v)
	if err != nil {
		return "null"
	}
	return string(b)
}

// CanonicalEqual reports whether two JSON-representable values are semantically equal (ignoring
// map key ordering and Go numeric type distinctions such as int64(5) vs float64(5)).
func CanonicalEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ba, errA := CanonicalJSONBytes(a)
	bb, errB := CanonicalJSONBytes(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ba, bb)
}

// ParseJSONObject parses raw JSON bytes into a map[string]any, preserving integer numbers cleanly.
// An empty string returns an empty map without error.
func ParseJSONObject(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("invalid JSON object: %v", err), err)
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, newError(ErrInvalidArgument, "JSON payload must be an object", nil)
	}
	return normalizeMap(obj), nil
}

// ParseJSONValue parses any valid JSON value string (string, number, bool, null, object, array).
func ParseJSONValue(raw string) (any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, newError(ErrInvalidArgument, "JSON value must not be empty", nil)
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("invalid JSON value: %v", err), err)
	}
	return normalizeValue(parsed), nil
}

// ApplyMergePatch applies an RFC 7396 JSON Merge Patch onto a deep copy of target.
// Null values in patch delete the corresponding key; nested JSON objects merge recursively.
func ApplyMergePatch(target, patch map[string]any) map[string]any {
	out := cloneMap(target)
	for k, pv := range patch {
		if pv == nil {
			delete(out, k)
			continue
		}
		if pm, ok := pv.(map[string]any); ok {
			if existing, ok := out[k].(map[string]any); ok {
				out[k] = ApplyMergePatch(existing, pm)
				continue
			}
			out[k] = ApplyMergePatch(map[string]any{}, pm)
			continue
		}
		out[k] = normalizeValue(deepCloneAny(pv))
	}
	return out
}

// ThreeWayDiffResult captures the field-level outcome of reconciling (base, local, remote).
type ThreeWayDiffResult struct {
	// Merged holds the resulting local field values (remote-only changes applied; local-only and
	// conflicting fields keep their local values so neither side's edit is lost).
	Merged map[string]any
	// NewBase holds the updated 3-way ancestor for every field:
	//   - remote-only or convergent -> updated to remote value
	//   - local-only or conflict -> preserved at base value (conflict keeps original base until resolved)
	NewBase map[string]any
	// Conflicts lists every field where local != base, remote != base, and local != remote.
	Conflicts []SyncConflict
	// RemoteChangedFields lists fields cleanly fast-forwarded from Feishu.
	RemoteChangedFields []string
	// LocalOnlyFields lists fields changed only locally (need outbound push).
	LocalOnlyFields []string
	// ConvergentFields lists fields independently changed to the exact same value on both sides.
	ConvergentFields []string
}

// ComputeThreeWayDiff performs a deterministic, field-level 3-way diff between base (last-synced
// snapshot), local (current Guild Hall state), and remote (current Feishu Base state).
//
// Rules (Master Plan Part 4.4, Part 7.7, WP-126):
//   - Remote-only change (!localChanged && remoteChanged): fast-forward local & base to remote.
//   - Local-only change (localChanged && !remoteChanged): keep local, record for outbound push.
//   - Convergent edit (localChanged && remoteChanged && local == remote): advance base to remote.
//   - Divergent both-sides edit (localChanged && remoteChanged && local != remote): emit
//     SyncConflict{Field, LocalJSON, RemoteJSON, BaseJSON} without losing either edit!
func ComputeThreeWayDiff(base, local, remote map[string]any) ThreeWayDiffResult {
	keySet := make(map[string]struct{}, len(base)+len(local)+len(remote))
	for k := range base {
		keySet[k] = struct{}{}
	}
	for k := range local {
		keySet[k] = struct{}{}
	}
	for k := range remote {
		keySet[k] = struct{}{}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	res := ThreeWayDiffResult{
		Merged:  make(map[string]any, len(keys)),
		NewBase: make(map[string]any, len(keys)),
	}

	for _, k := range keys {
		bv, hasBase := base[k]
		lv, hasLocal := local[k]
		rv, hasRemote := remote[k]
		if !hasBase {
			bv = nil
		}
		if !hasLocal {
			lv = nil
		}
		if !hasRemote {
			rv = nil
		}

		localChanged := !CanonicalEqual(lv, bv)
		remoteChanged := !CanonicalEqual(rv, bv)

		switch {
		case !localChanged && !remoteChanged:
			if hasLocal && lv != nil {
				res.Merged[k] = deepCloneAny(lv)
			}
			if hasBase && bv != nil {
				res.NewBase[k] = deepCloneAny(bv)
			}

		case !localChanged && remoteChanged:
			// Remote-only edit: cleanly fast-forward local & base to remote.
			if hasRemote && rv != nil {
				res.Merged[k] = deepCloneAny(rv)
				res.NewBase[k] = deepCloneAny(rv)
			}
			res.RemoteChangedFields = append(res.RemoteChangedFields, k)

		case localChanged && !remoteChanged:
			// Local-only edit: preserve local; keep base until push confirms.
			if hasLocal && lv != nil {
				res.Merged[k] = deepCloneAny(lv)
			}
			if hasBase && bv != nil {
				res.NewBase[k] = deepCloneAny(bv)
			}
			res.LocalOnlyFields = append(res.LocalOnlyFields, k)

		default:
			// Both sides changed relative to base.
			if CanonicalEqual(lv, rv) {
				// Convergent edit: both sides converged on the exact same value.
				if hasRemote && rv != nil {
					res.Merged[k] = deepCloneAny(rv)
					res.NewBase[k] = deepCloneAny(rv)
				}
				res.ConvergentFields = append(res.ConvergentFields, k)
			} else {
				// True conflict: preserve local value, preserve base, capture full 3-way snapshot.
				if hasLocal && lv != nil {
					res.Merged[k] = deepCloneAny(lv)
				}
				if hasBase && bv != nil {
					res.NewBase[k] = deepCloneAny(bv)
				}
				res.Conflicts = append(res.Conflicts, SyncConflict{
					Field:      k,
					LocalJSON:  CanonicalJSONString(lv),
					RemoteJSON: CanonicalJSONString(rv),
					BaseJSON:   CanonicalJSONString(bv),
				})
			}
		}
	}

	return res
}

func normalizeMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeValue(v)
	}
	return out
}

func normalizeValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case float64:
		// Normalize integral float64 (from standard json.Unmarshal) to int64 so int64(5) == float64(5).
		if x == float64(int64(x)) {
			return int64(x)
		}
		return x
	case float32:
		f := float64(x)
		if f == float64(int64(f)) {
			return int64(f)
		}
		return f
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case map[string]any:
		return normalizeMap(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = normalizeValue(elem)
		}
		return out
	default:
		return v
	}
}
