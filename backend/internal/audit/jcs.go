package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// CanonicalJSON serializes v according to RFC 8785 (JSON Canonicalization Scheme, JCS):
//   - No insignificant whitespace.
//   - Object property names sorted by UTF-16 code unit order (RFC 8785 §3.2.3).
//   - Strings escaped per RFC 8785 §3.2.2.2 (no HTML escaping of <, >, &; no escaping of /).
//   - Numbers formatted per RFC 8785 §3.2.2.3 / ECMAScript Number::toString (-0 -> 0; NaN/Inf rejected).
func CanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonical(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CanonicalizeRawJSON parses a JSON document and re-encodes it in RFC 8785 canonical form.
func CanonicalizeRawJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, fmt.Errorf("audit: parse json: %w", err)
	}
	// Reject trailing garbage after the first JSON value.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("audit: unexpected trailing data after JSON value")
	}
	return CanonicalJSON(val)
}

func writeCanonical(buf *bytes.Buffer, v any) error {
	if v == nil {
		buf.WriteString("null")
		return nil
	}
	switch x := v.(type) {
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil
	case string:
		writeJCSString(buf, x)
		return nil
	case int:
		buf.WriteString(strconv.Itoa(x))
		return nil
	case int8:
		buf.WriteString(strconv.FormatInt(int64(x), 10))
		return nil
	case int16:
		buf.WriteString(strconv.FormatInt(int64(x), 10))
		return nil
	case int32:
		buf.WriteString(strconv.FormatInt(int64(x), 10))
		return nil
	case int64:
		buf.WriteString(strconv.FormatInt(x, 10))
		return nil
	case uint:
		buf.WriteString(strconv.FormatUint(uint64(x), 10))
		return nil
	case uint8:
		buf.WriteString(strconv.FormatUint(uint64(x), 10))
		return nil
	case uint16:
		buf.WriteString(strconv.FormatUint(uint64(x), 10))
		return nil
	case uint32:
		buf.WriteString(strconv.FormatUint(uint64(x), 10))
		return nil
	case uint64:
		buf.WriteString(strconv.FormatUint(x, 10))
		return nil
	case float32:
		return writeJCSFloat(buf, float64(x))
	case float64:
		return writeJCSFloat(buf, x)
	case json.Number:
		return writeJCSNumber(buf, x)
	case json.RawMessage:
		if len(x) == 0 {
			buf.WriteString("null")
			return nil
		}
		canon, err := CanonicalizeRawJSON(x)
		if err != nil {
			return err
		}
		buf.Write(canon)
		return nil
	case map[string]any:
		if x == nil {
			buf.WriteString("null")
			return nil
		}
		return writeJCSMap(buf, x)
	case []any:
		if x == nil {
			buf.WriteString("null")
			return nil
		}
		buf.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	default:
		// Handle typed slices, maps, structs, and custom json.Marshaler by round-tripping
		// through encoding/json and then canonicalizing the parsed JSON value.
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			buf.WriteString("null")
			return nil
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("audit: marshal %T: %w", v, err)
		}
		canon, err := CanonicalizeRawJSON(raw)
		if err != nil {
			return err
		}
		buf.Write(canon)
		return nil
	}
}

func writeJCSMap(buf *bytes.Buffer, m map[string]any) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return compareUTF16(keys[i], keys[j]) < 0
	})
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeJCSString(buf, k)
		buf.WriteByte(':')
		if err := writeCanonical(buf, m[k]); err != nil {
			return err
		}
	}
	buf.WriteByte('}')
	return nil
}

// compareUTF16 compares two UTF-8 strings by their UTF-16 code unit sequences (RFC 8785 §3.2.3).
func compareUTF16(a, b string) int {
	au := utf16.Encode([]rune(a))
	bu := utf16.Encode([]rune(b))
	for i := 0; i < len(au) && i < len(bu); i++ {
		if au[i] < bu[i] {
			return -1
		}
		if au[i] > bu[i] {
			return 1
		}
	}
	if len(au) < len(bu) {
		return -1
	}
	if len(au) > len(bu) {
		return 1
	}
	return 0
}

// writeJCSString encodes a JSON string per RFC 8785 §3.2.2.2.
func writeJCSString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r >= 0 && r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

func writeJCSNumber(buf *bytes.Buffer, n json.Number) error {
	s := string(n)
	// Preserve exact 64-bit integers (such as ms-UTC timestamps and large seqs) when there is no
	// decimal point or exponent and the integer fits in int64/uint64.
	if !strings.ContainsAny(s, ".eE") {
		if s == "-0" {
			buf.WriteByte('0')
			return nil
		}
		if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
			buf.WriteString(strconv.FormatInt(iv, 10))
			return nil
		}
		if uv, err := strconv.ParseUint(s, 10, 64); err == nil {
			buf.WriteString(strconv.FormatUint(uv, 10))
			return nil
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("audit: invalid JSON number %q: %w", s, err)
	}
	return writeJCSFloat(buf, f)
}

// writeJCSFloat formats an IEEE 754 float64 according to ECMAScript Number::toString / RFC 8785 §3.2.2.3.
func writeJCSFloat(buf *bytes.Buffer, f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("audit: non-finite number %v is not valid in canonical JSON", f)
	}
	if f == 0 {
		buf.WriteByte('0')
		return nil
	}
	if f < 0 {
		buf.WriteByte('-')
		f = -f
	}
	// Shortest round-trip decimal representation in scientific notation: e.g. "3.333333333333333e+08".
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	eIdx := strings.IndexByte(sci, 'e')
	mant := sci[:eIdx]
	exp, err := strconv.Atoi(sci[eIdx+1:])
	if err != nil {
		return err
	}
	digits := strings.Replace(mant, ".", "", 1)
	k := len(digits) // number of significant decimal digits
	n := exp + 1     // decimal point position: value = 0.<digits> * 10^n

	switch {
	case k <= n && n <= 21:
		// Integer notation without scientific exponent (up to 10^20, i.e., n <= 21).
		buf.WriteString(digits)
		for i := 0; i < n-k; i++ {
			buf.WriteByte('0')
		}
	case 0 < n && n <= 21:
		// Fixed decimal with digits before and after the decimal point.
		buf.WriteString(digits[:n])
		buf.WriteByte('.')
		buf.WriteString(digits[n:])
	case -6 < n && n <= 0:
		// Small fixed decimal: 0.000...digits (values >= 1e-6).
		buf.WriteString("0.")
		for i := 0; i < -n; i++ {
			buf.WriteByte('0')
		}
		buf.WriteString(digits)
	default:
		// Scientific notation: d[.ddd]e+exp or e-exp without leading zeroes in the exponent.
		buf.WriteByte(digits[0])
		if k > 1 {
			buf.WriteByte('.')
			buf.WriteString(digits[1:])
		}
		buf.WriteByte('e')
		if exp >= 0 {
			buf.WriteByte('+')
		}
		buf.WriteString(strconv.Itoa(exp))
	}
	return nil
}
