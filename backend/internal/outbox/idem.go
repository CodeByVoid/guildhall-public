package outbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
)

// DeriveIdempotencyKey computes a deterministic RFC 4122-formatted UUIDv5-style idempotency key
// (36 chars, compatible with Feishu's `uuid` parameter and standard HTTP Idempotency-Key headers)
// from the canonical tuple (kind, target, originKind, originID, payload).
func DeriveIdempotencyKey(kind Kind, target, originKind, originID string, payload []byte) string {
	h := sha256.New()
	writeLenPrefixed(h, "guildhall:outbox:idem:v1")
	writeLenPrefixed(h, string(kind))
	writeLenPrefixed(h, target)
	writeLenPrefixed(h, originKind)
	writeLenPrefixed(h, originID)
	var lb [8]byte
	binary.BigEndian.PutUint64(lb[:], uint64(len(payload)))
	_, _ = h.Write(lb[:])
	_, _ = h.Write(payload)
	return formatDeterministicUUID(h.Sum(nil))
}

// DeriveRetryIdempotencyKey computes a fresh deterministic idempotency key for a human-authorized
// RunAgain resolution linked to an older side effect (Master Plan C19).
func DeriveRetryIdempotencyKey(prevIdemKey, newSideEffectID string) string {
	h := sha256.New()
	writeLenPrefixed(h, "guildhall:outbox:retry:v1")
	writeLenPrefixed(h, prevIdemKey)
	writeLenPrefixed(h, newSideEffectID)
	return formatDeterministicUUID(h.Sum(nil))
}

func writeLenPrefixed(h interface{ Write([]byte) (int, error) }, s string) {
	var lb [8]byte
	binary.BigEndian.PutUint64(lb[:], uint64(len(s)))
	_, _ = h.Write(lb[:])
	_, _ = h.Write([]byte(s))
}

func formatDeterministicUUID(sum []byte) string {
	var u [16]byte
	copy(u[:], sum[:16])
	// Set RFC 4122 version 5 and variant bits so strict UUID validators accept the key.
	u[6] = (u[6] & 0x0f) | 0x50
	u[8] = (u[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// payloadEnvelope persists optional outbox metadata (notice flag, lock fencing reference, retry_of)
// inside SQLite `side_effect.payload_blob` without altering migrations 0001-0003 (ADR 0105).
type payloadEnvelope struct {
	OutboxV1     bool            `json:"__outbox_v1"`
	BlobSHA256   string          `json:"blob,omitempty"`
	InlineJSON   json.RawMessage `json:"inline_json,omitempty"`
	InlineBase64 string          `json:"inline_b64,omitempty"`
	Notice       bool            `json:"notice,omitempty"`
	LockResource string          `json:"lock_resource,omitempty"`
	FencingToken int64           `json:"fencing_token,omitempty"`
	RetryOf      string          `json:"retry_of,omitempty"`
}

type decodedPayload struct {
	BlobSHA256   string
	Inline       []byte
	HasInline    bool
	Notice       bool
	LockResource string
	FencingToken int64
	RetryOf      string
}

func encodePayloadBlob(blobSHA string, inline []byte, notice bool, lockResource string, fencingToken int64, retryOf string) (string, error) {
	needsEnvelope := notice || lockResource != "" || fencingToken != 0 || retryOf != ""
	if !needsEnvelope {
		if blobSHA != "" {
			return blobSHA, nil
		}
		if len(inline) == 0 {
			return "", nil
		}
		trimmed := bytes.TrimSpace(inline)
		// Avoid ambiguity if raw payload happens to be a 64-hex string or carries our envelope marker.
		if !blob.ValidSHA256(string(trimmed)) && !bytes.Contains(trimmed, []byte(`"__outbox_v1"`)) && json.Valid(trimmed) {
			return string(inline), nil
		}
	}

	env := payloadEnvelope{
		OutboxV1:     true,
		BlobSHA256:   blobSHA,
		Notice:       notice,
		LockResource: lockResource,
		FencingToken: fencingToken,
		RetryOf:      retryOf,
	}
	if blobSHA == "" && len(inline) > 0 {
		if json.Valid(inline) {
			env.InlineJSON = json.RawMessage(inline)
		} else {
			env.InlineBase64 = base64.StdEncoding.EncodeToString(inline)
		}
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("outbox: marshal payload envelope: %w", err)
	}
	return string(raw), nil
}

func decodePayloadBlob(kind Kind, stored string) (decodedPayload, error) {
	if stored == "" {
		return decodedPayload{}, nil
	}
	if blob.ValidSHA256(stored) {
		return decodedPayload{BlobSHA256: stored}, nil
	}
	trimmed := strings.TrimSpace(stored)
	if strings.HasPrefix(trimmed, "{") && strings.Contains(trimmed, `"__outbox_v1"`) {
		var env payloadEnvelope
		if err := json.Unmarshal([]byte(trimmed), &env); err == nil && env.OutboxV1 {
			out := decodedPayload{
				BlobSHA256:   env.BlobSHA256,
				Notice:       env.Notice,
				LockResource: env.LockResource,
				FencingToken: env.FencingToken,
				RetryOf:      env.RetryOf,
			}
			if len(env.InlineJSON) > 0 {
				out.Inline = append([]byte(nil), env.InlineJSON...)
				out.HasInline = true
				if !out.Notice && allowsNoticeKind(kind) && jsonHasNoticeFlag(out.Inline) {
					out.Notice = true
				}
			} else if env.InlineBase64 != "" {
				raw, err := base64.StdEncoding.DecodeString(env.InlineBase64)
				if err != nil {
					return decodedPayload{}, fmt.Errorf("outbox: decode inline payload: %w", err)
				}
				out.Inline = raw
				out.HasInline = true
			}
			return out, nil
		}
	}

	inline := []byte(stored)
	return decodedPayload{
		Inline:    inline,
		HasInline: true,
		Notice:    allowsNoticeKind(kind) && jsonHasNoticeFlag(inline),
	}, nil
}

func allowsNoticeKind(kind Kind) bool {
	return kind == KindFeishuMessagePost || kind == KindFeishuCardUpdate
}

// jsonHasNoticeFlag detects Master Plan C19 [V6] `notice = 1` (or `notice = true`) in a JSON payload.
func jsonHasNoticeFlag(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var obj struct {
		Notice any `json:"notice"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return false
	}
	switch v := obj.Notice.(type) {
	case bool:
		return v
	case float64:
		return v == 1
	case string:
		return v == "1" || strings.EqualFold(v, "true")
	default:
		return false
	}
}
