// Package capsgen turns limits.yaml into the Go tables of package limits (Dev Plan §19.4).
//
// It is used by `go generate ./internal/limits` and by the limits test that checks tables.go is
// current. Generated code holds every value in unexported fields behind getters, so no caller can
// change a cap after limits.For has built it.
package capsgen

import (
	"bytes"
	"fmt"
	"go/format"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// Spec is the parsed limits.yaml.
type Spec struct {
	Profiles    []string `yaml:"profiles"`
	DiskClasses []string `yaml:"disk_classes"`
	ProfileCaps []Row    `yaml:"profile_caps"`
	DiskCaps    []Row    `yaml:"disk_caps"`
}

// Row is one cap.
type Row struct {
	Name   string   `yaml:"name"`
	Key    string   `yaml:"key"`
	Kind   string   `yaml:"kind"`
	Zero   string   `yaml:"zero"`
	Values []string `yaml:"values"`
	Doc    string   `yaml:"doc"`
	Spec   string   `yaml:"spec"`
}

var (
	goTypes = map[string]string{
		"count": "int", "bytes": "uint64", "duration": "time.Duration", "bool": "bool", "string": "string",
	}
	bytesRE = regexp.MustCompile(`^(\d+)(KiB|MiB|GiB)?$`)
	keyRE   = regexp.MustCompile(`^[a-z]+(\.[a-z0-9_]+)+$`)
)

// Generate parses limits.yaml and returns gofmt-ed Go source for package limits.
func Generate(src []byte) ([]byte, error) {
	var s Spec
	dec := yaml.NewDecoder(bytes.NewReader(src))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("capsgen: parse limits.yaml: %w", err)
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := s.emit(&b); err != nil {
		return nil, err
	}
	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, fmt.Errorf("capsgen: gofmt generated code: %w", err)
	}
	return out, nil
}

func (s Spec) validate() error {
	if len(s.Profiles) == 0 || len(s.DiskClasses) == 0 {
		return fmt.Errorf("capsgen: profiles and disk_classes must be listed")
	}
	names := map[string]bool{}
	keys := map[string]bool{}
	check := func(rows []Row, want int, table string) error {
		for _, r := range rows {
			if err := r.validate(want); err != nil {
				return fmt.Errorf("capsgen: %s row %q: %w", table, r.Name, err)
			}
			if names[r.Name] {
				return fmt.Errorf("capsgen: duplicate name %q", r.Name)
			}
			names[r.Name] = true
			if r.Key != "" && keys[r.Key] {
				return fmt.Errorf("capsgen: duplicate key %q", r.Key)
			}
			keys[r.Key] = r.Key != ""
		}
		return nil
	}
	if err := check(s.ProfileCaps, len(s.Profiles), "profile_caps"); err != nil {
		return err
	}
	return check(s.DiskCaps, len(s.DiskClasses), "disk_caps")
}

func (r Row) validate(want int) error {
	if r.Name == "" || !unicode.IsUpper(rune(r.Name[0])) {
		return fmt.Errorf("name must be an exported Go identifier")
	}
	if _, ok := goTypes[r.Kind]; !ok {
		return fmt.Errorf("unknown kind %q", r.Kind)
	}
	if len(r.Values) != want {
		return fmt.Errorf("has %d values, want %d", len(r.Values), want)
	}
	if r.Doc == "" || r.Spec == "" {
		return fmt.Errorf("doc and spec are required")
	}
	if r.Key != "" && (r.Kind == "string" || !keyRE.MatchString(r.Key)) {
		return fmt.Errorf("key %q: string rows cannot be overridden; keys look like caps.name", r.Key)
	}
	for _, v := range r.Values {
		if _, err := literal(r.Kind, v); err != nil {
			return err
		}
	}
	return nil
}

// literal returns the Go expression for one yaml value of the given kind.
func literal(kind, v string) (string, error) {
	switch kind {
	case "count":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return "", fmt.Errorf("count %q is not a non-negative integer", v)
		}
		return strconv.Itoa(n), nil
	case "bytes":
		m := bytesRE.FindStringSubmatch(v)
		if m == nil {
			return "", fmt.Errorf("bytes %q: want <integer>[KiB|MiB|GiB]", v)
		}
		if m[2] == "" {
			return m[1], nil
		}
		return m[1] + " * " + strings.ToLower(m[2][:1]) + "ib", nil
	case "duration":
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return "", fmt.Errorf("duration %q: want a positive Go duration", v)
		}
		if d%time.Minute == 0 {
			return fmt.Sprintf("%d * time.Minute", d/time.Minute), nil
		}
		return fmt.Sprintf("%d * time.Second", d/time.Second), nil
	case "bool":
		b, err := strconv.ParseBool(v)
		if err != nil {
			return "", fmt.Errorf("bool %q: %w", v, err)
		}
		return strconv.FormatBool(b), nil
	default:
		return strconv.Quote(v), nil
	}
}

// field is the unexported struct field name of a row.
func field(name string) string {
	i := 0
	for i < len(name) && unicode.IsUpper(rune(name[i])) {
		i++
	}
	if i > 1 && i < len(name) {
		i-- // keep the capital that starts the next word: ACPProcesses -> acpProcesses
	}
	return strings.ToLower(name[:i]) + name[i:]
}

// constName turns "disk-small" into "DiskSmall", "lean" into "Lean".
func constName(v string) string {
	var b strings.Builder
	for _, part := range strings.Split(v, "-") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}
