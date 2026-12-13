package main

import (
	"slices"
	"testing"
)

func TestParseICUValid(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantParams map[string]PlaceholderKind
		wantSelect map[string][]string
		wantLit    string
	}{
		{
			name:       "plain English with apostrophe",
			input:      "Guild Hall can't reach the hub's disk.",
			wantParams: map[string]PlaceholderKind{},
			wantLit:    "Guild Hall can't reach the hub's disk.",
		},
		{
			name:       "escaped quotes and braces",
			input:      "Use ''{start}'' and '{literal}' with {end}.",
			wantParams: map[string]PlaceholderKind{"start": PlaceholderSimple, "end": PlaceholderSimple},
			wantLit:    "Use ' ' and {literal} with  .",
		},
		{
			name:       "formatted number and date",
			input:      "Version {n, number, integer} on {date, date, short}",
			wantParams: map[string]PlaceholderKind{"n": PlaceholderNumber, "date": PlaceholderDate},
		},
		{
			name:       "plural with exact zero and nested arg",
			input:      "{count, plural, =0 {No items for {name}} one {{name} handed you # item} other {{name} handed you # items}}",
			wantParams: map[string]PlaceholderKind{"count": PlaceholderPlural, "name": PlaceholderSimple},
		},
		{
			name:       "plural with offset",
			input:      "{n, plural, offset:1 =0 {Nobody} =1 {Just {first}} one {{first} and # other} other {{first} and # others}}",
			wantParams: map[string]PlaceholderKind{"n": PlaceholderPlural, "first": PlaceholderSimple},
		},
		{
			name:       "select profile chip",
			input:      "{profile, select, lean {8 GB baseline} standard {16 GB} other {24 GB+}}",
			wantParams: map[string]PlaceholderKind{"profile": PlaceholderSelect},
			wantSelect: map[string][]string{"profile": {"lean", "other", "standard"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := ParseICU(tc.input)
			if err != nil {
				t.Fatalf("ParseICU(%q) unexpected error: %v", tc.input, err)
			}
			ph, _ := ExtractPlaceholders(ast)
			if len(ph) != len(tc.wantParams) {
				t.Fatalf("got %d placeholders (%v), want %d (%v)", len(ph), ph, len(tc.wantParams), tc.wantParams)
			}
			for name, kind := range tc.wantParams {
				got, ok := ph[name]
				if !ok {
					t.Errorf("missing placeholder %q", name)
					continue
				}
				if got.Kind != kind {
					t.Errorf("placeholder %q kind = %q, want %q", name, got.Kind, kind)
				}
				if wantCases, ok := tc.wantSelect[name]; ok {
					if !slices.Equal(got.SelectKeys, wantCases) {
						t.Errorf("select %q cases = %v, want %v", name, got.SelectKeys, wantCases)
					}
				}
			}
			if tc.wantLit != "" {
				if gotLit := JoinedLiteralText(ast); gotLit != tc.wantLit {
					t.Errorf("JoinedLiteralText = %q, want %q", gotLit, tc.wantLit)
				}
			}
		})
	}
}

func TestParseICUInvalid(t *testing.T) {
	invalid := []struct {
		name  string
		input string
	}{
		{"unclosed brace", "Hello {name"},
		{"stray closing brace", "Hello name}"},
		{"empty placeholder", "Hello {}"},
		{"bad placeholder name", "Hello {123}"},
		{"unsupported type", "{x, bogus, foo}"},
		{"plural missing other", "{n, plural, one {# item}}"},
		{"plural duplicate selector", "{n, plural, one {# a} one {# b} other {# c}}"},
		{"plural bad selector", "{n, plural, bogus {# a} other {# b}}"},
		{"select missing other", "{p, select, lean {8 GB baseline}}"},
		{"select duplicate selector", "{p, select, lean {a} lean {b} other {c}}"},
		{"unterminated quoted brace", "Literal '{unclosed"},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseICU(tc.input); err == nil {
				t.Fatalf("ParseICU(%q) expected error, got nil", tc.input)
			}
		})
	}
}
