package audit

import (
	"encoding/json"
	"math"
	"testing"
)

func TestCanonicalJSONRFC8785KeyOrderUTF16(t *testing.T) {
	// Official RFC 8785 §3.2.3 sorting test vector:
	// UTF-16 code units order: "\r" (0x000D) < "1" (0x0031) < "€" (0x20AC) < "😀" (0xD83D 0xDE00) < "\ufb33" (0xFB33).
	// Notice UTF-8 byte order would wrongly place "😀" (0xF0...) AFTER "\ufb33" (0xEF...).
	in := map[string]any{
		"\ufb33":     "Hebrew Letter Dalet With Dagesh",
		"\U0001f600": "Emoji: Grinning Face",
		"\u20ac":     "Euro Sign",
		"\r":         "Carriage Return",
		"1":          "One",
		"\u0080":     "Control",
		"ö":          "Latin Small Letter O With Diaeresis",
	}
	got, err := CanonicalJSON(in)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"\r":"Carriage Return","1":"One","` + "\u0080" + `":"Control","ö":"Latin Small Letter O With Diaeresis","€":"Euro Sign","😀":"Emoji: Grinning Face","` + "\ufb33" + `":"Hebrew Letter Dalet With Dagesh"}`
	if string(got) != want {
		t.Fatalf("RFC 8785 UTF-16 key order mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestCanonicalJSONStringsNoHTMLEscaping(t *testing.T) {
	in := map[string]any{
		"html": "<script>&\"'/</script>",
		"ctrl": "\x00\b\f\n\r\t\x1f",
	}
	got, err := CanonicalJSON(in)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ctrl":"\u0000\b\f\n\r\t\u001f","html":"<script>&\"'/</script>"}`
	if string(got) != want {
		t.Fatalf("string encoding mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestCanonicalJSONNumbers(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{0.0, "0"},
		{math.Copysign(0, -1), "0"},
		{json.Number("-0"), "0"},
		{int64(9007199254740993), "9007199254740993"},
		{json.Number("1765500000123"), "1765500000123"},
		{1e20, "100000000000000000000"},
		{1e21, "1e+21"},
		{1e-6, "0.000001"},
		{1e-7, "1e-7"},
		{333333333.33333329, "333333333.3333333"},
		{-0.000001, "-0.000001"},
		{1.0, "1"},
	}
	for _, tc := range cases {
		got, err := CanonicalJSON(tc.in)
		if err != nil {
			t.Errorf("CanonicalJSON(%v) err = %v", tc.in, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("CanonicalJSON(%v) = %s, want %s", tc.in, got, tc.want)
		}
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := CanonicalJSON(bad); err == nil {
			t.Errorf("CanonicalJSON(%v) = nil, want error", bad)
		}
	}
}

func TestCanonicalJSONDeterminism(t *testing.T) {
	raw1 := []byte(`{ "z": [1, 2, {"b": true, "a": null}], "a": "hello/world" }`)
	raw2 := []byte(`{"a":"hello\/world","z":[1.0,2.00,{"a":null,"b":true}]}`)
	c1, err := CanonicalizeRawJSON(raw1)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := CanonicalizeRawJSON(raw2)
	if err != nil {
		t.Fatal(err)
	}
	if string(c1) != string(c2) {
		t.Fatalf("non-deterministic canonicalization:\nc1: %s\nc2: %s", c1, c2)
	}
	want := `{"a":"hello/world","z":[1,2,{"a":null,"b":true}]}`
	if string(c1) != want {
		t.Fatalf("got %s, want %s", c1, want)
	}
}
