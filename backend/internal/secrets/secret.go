package secrets

import (
	"encoding"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
)

// Redacted is the constant placeholder emitted whenever a Secret or Secrets value is formatted,
// marshaled, or logged (Dev Plan §16.5, §16.11).
const Redacted = "[redacted]"

// Secret wraps a single sensitive credential value so it cannot accidentally leak into logs,
// fmt formatting, JSON/text serialization, or audit details.
//
// Callers must invoke Value() or Bytes() explicitly at encryption or process-spawn boundaries,
// and call Zero() when the secret is no longer needed.
type Secret struct {
	raw []byte
}

var (
	_ fmt.Stringer           = Secret{}
	_ fmt.GoStringer         = Secret{}
	_ fmt.Formatter          = Secret{}
	_ encoding.TextMarshaler = Secret{}
	_ json.Marshaler         = Secret{}
	_ slog.LogValuer         = Secret{}
)

// NewSecret constructs a Secret copying the UTF-8 bytes of v.
func NewSecret(v string) Secret {
	if v == "" {
		return Secret{}
	}
	buf := make([]byte, len(v))
	copy(buf, v)
	return Secret{raw: buf}
}

// NewSecretBytes constructs a Secret holding an independent copy of b.
func NewSecretBytes(b []byte) Secret {
	if len(b) == 0 {
		return Secret{}
	}
	buf := make([]byte, len(b))
	copy(buf, b)
	return Secret{raw: buf}
}

// IsEmpty reports whether the secret holds zero bytes.
func (s Secret) IsEmpty() bool { return len(s.raw) == 0 }

// Len returns the byte length of the secret without revealing its contents.
func (s Secret) Len() int { return len(s.raw) }

// Value returns the raw secret string. Use only at explicit decrypt/injection boundaries.
func (s Secret) Value() string {
	if len(s.raw) == 0 {
		return ""
	}
	return string(s.raw)
}

// Bytes returns a fresh copy of the raw secret bytes. Callers should zero the returned slice
// via ZeroBytes once finished.
func (s Secret) Bytes() []byte {
	if len(s.raw) == 0 {
		return nil
	}
	out := make([]byte, len(s.raw))
	copy(out, s.raw)
	return out
}

// Zero overwrites the underlying byte buffer with zeros and clears the slice reference.
func (s *Secret) Zero() {
	if s == nil {
		return
	}
	ZeroBytes(s.raw)
	s.raw = nil
}

// String always returns "[redacted]".
func (Secret) String() string { return Redacted }

// GoString always returns "[redacted]".
func (Secret) GoString() string { return Redacted }

// Format ensures every fmt verb (%v, %+v, %#v, %s, %q, %x, etc.) writes "[redacted]".
func (Secret) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, Redacted)
}

// MarshalText always returns "[redacted]".
func (Secret) MarshalText() ([]byte, error) { return []byte(Redacted), nil }

// MarshalJSON always returns the JSON string `"[redacted]"`.
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + Redacted + `"`), nil }

// LogValue always returns slog.StringValue("[redacted]").
func (Secret) LogValue() slog.Value { return slog.StringValue(Redacted) }

// Secrets holds a set of named secret environment variables or credential values passed to
// executor spawn boundaries (Dev Plan §16.5). Its formatting, marshaling, and slog.LogValuer
// implementations ALWAYS emit "[redacted]" regardless of contents.
type Secrets struct {
	entries map[string]Secret
}

var (
	_ fmt.Stringer           = (*Secrets)(nil)
	_ fmt.GoStringer         = (*Secrets)(nil)
	_ fmt.Formatter          = (*Secrets)(nil)
	_ encoding.TextMarshaler = (*Secrets)(nil)
	_ json.Marshaler         = (*Secrets)(nil)
	_ slog.LogValuer         = (*Secrets)(nil)
)

// NewSecrets creates a Secrets collection copied from kv.
func NewSecrets(kv map[string]string) *Secrets {
	s := &Secrets{entries: make(map[string]Secret, len(kv))}
	for k, v := range kv {
		s.entries[k] = NewSecret(v)
	}
	return s
}

// Set stores a copy of value under key.
func (s *Secrets) Set(key, value string) {
	if s.entries == nil {
		s.entries = make(map[string]Secret)
	}
	if prev, ok := s.entries[key]; ok {
		prev.Zero()
	}
	s.entries[key] = NewSecret(value)
}

// SetSecret stores a copy of val under key.
func (s *Secrets) SetSecret(key string, val Secret) {
	if s.entries == nil {
		s.entries = make(map[string]Secret)
	}
	if prev, ok := s.entries[key]; ok {
		prev.Zero()
	}
	s.entries[key] = NewSecretBytes(val.Bytes())
}

// Get retrieves a copy of the Secret stored under key.
func (s *Secrets) Get(key string) (Secret, bool) {
	if s == nil || s.entries == nil {
		return Secret{}, false
	}
	val, ok := s.entries[key]
	if !ok {
		return Secret{}, false
	}
	return NewSecretBytes(val.raw), true
}

// Keys returns the sorted list of variable names stored in s (never their values).
func (s *Secrets) Keys() []string {
	if s == nil || len(s.entries) == 0 {
		return nil
	}
	keys := make([]string, 0, len(s.entries))
	for k := range s.entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Len returns the number of secret entries stored in s.
func (s *Secrets) Len() int {
	if s == nil {
		return 0
	}
	return len(s.entries)
}

// EnvSlice returns sorted "KEY=VALUE" entries for explicit injection into exec.Cmd.Env.
// Callers must never log the returned slice.
func (s *Secrets) EnvSlice() []string {
	if s == nil || len(s.entries) == 0 {
		return nil
	}
	keys := s.Keys()
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+s.entries[k].Value())
	}
	return out
}

// ApplyEnv returns a new environment slice combining base with s, replacing any existing
// entries whose keys collide with s. Callers must never log the returned slice.
func (s *Secrets) ApplyEnv(base []string) []string {
	if s == nil || len(s.entries) == 0 {
		return slices.Clone(base)
	}
	out := make([]string, 0, len(base)+len(s.entries))
	for _, entry := range base {
		k, _, _ := strings.Cut(entry, "=")
		if _, overridden := s.entries[k]; overridden {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, s.EnvSlice()...)
	return out
}

// Scrub replaces any non-empty secret value contained in text with "[redacted]".
// This provides defense in depth when wrapping external CLI or HTTP error strings.
func (s *Secrets) Scrub(text string) string {
	if s == nil || text == "" {
		return text
	}
	out := text
	for _, sec := range s.entries {
		if sec.Len() == 0 {
			continue
		}
		out = strings.ReplaceAll(out, sec.Value(), Redacted)
	}
	return out
}

// Zero wipes every stored Secret buffer in place and clears the map.
func (s *Secrets) Zero() {
	if s == nil {
		return
	}
	for k, sec := range s.entries {
		sec.Zero()
		delete(s.entries, k)
	}
}

// String always returns "[redacted]".
func (Secrets) String() string { return Redacted }

// GoString always returns "[redacted]".
func (Secrets) GoString() string { return Redacted }

// Format ensures every fmt verb writes "[redacted]".
func (Secrets) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, Redacted)
}

// MarshalText always returns "[redacted]".
func (Secrets) MarshalText() ([]byte, error) { return []byte(Redacted), nil }

// MarshalJSON always returns `"[redacted]"`.
func (Secrets) MarshalJSON() ([]byte, error) { return []byte(`"` + Redacted + `"`), nil }

// LogValue always returns slog.StringValue("[redacted]").
func (Secrets) LogValue() slog.Value { return slog.StringValue(Redacted) }

// ScrubString replaces occurrences of any non-empty secret in text with "[redacted]".
func ScrubString(text string, secs ...Secret) string {
	if text == "" {
		return text
	}
	out := text
	for _, s := range secs {
		if s.Len() == 0 {
			continue
		}
		out = strings.ReplaceAll(out, s.Value(), Redacted)
	}
	return out
}

// ZeroBytes overwrites b with zeros.
func ZeroBytes(b []byte) {
	clear(b)
}
