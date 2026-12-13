package coverage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// image is the subset of a Buf image (JSON form of google.protobuf.FileDescriptorSet) the check needs.
type image struct {
	File []struct {
		Name        string    `json:"name"`
		MessageType []message `json:"messageType"`
		EnumType    []enum    `json:"enumType"`
		Service     []struct {
			Name   string `json:"name"`
			Method []struct {
				Name string `json:"name"`
			} `json:"method"`
		} `json:"service"`
	} `json:"file"`
}

type message struct {
	Name  string `json:"name"`
	Field []struct {
		Name       string `json:"name"`
		OneofIndex *int   `json:"oneofIndex"`
	} `json:"field"`
	OneofDecl []struct {
		Name string `json:"name"`
	} `json:"oneofDecl"`
	NestedType []message `json:"nestedType"`
	EnumType   []enum    `json:"enumType"`
}

type enum struct {
	Name  string `json:"name"`
	Value []struct {
		Name string `json:"name"`
	} `json:"value"`
}

// surface is everything the protos define, as flat name sets.
type surface struct {
	methods    map[string]bool // Service.Method
	messages   map[string]bool // Message
	fields     map[string]bool // Message.field
	enumValues map[string]bool // Enum.VALUE
	eventCases map[string]bool // Event.payload oneof field names
}

func loadSurface(t *testing.T) surface {
	t.Helper()
	buf := os.Getenv("BUF")
	if buf == "" {
		buf = "buf"
	}
	out := filepath.Join(t.TempDir(), "image.json")
	cmd := exec.Command("sh", "-c", buf+` build --exclude-source-info -o "$0"`, out)
	cmd.Dir = ".."
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("buf build failed (set BUF to the buf command): %v\n%s", err, msg)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read image: %v", err)
	}
	var img image
	if err := json.Unmarshal(raw, &img); err != nil {
		t.Fatalf("decode image: %v", err)
	}
	s := surface{map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}}
	var addEnum func(e enum)
	addEnum = func(e enum) {
		for _, v := range e.Value {
			s.enumValues[e.Name+"."+v.Name] = true
		}
	}
	var addMsg func(m message)
	addMsg = func(m message) {
		s.messages[m.Name] = true
		for _, f := range m.Field {
			s.fields[m.Name+"."+f.Name] = true
			if m.Name == "Event" && f.OneofIndex != nil && m.OneofDecl[*f.OneofIndex].Name == "payload" {
				s.eventCases[f.Name] = true
			}
		}
		for _, n := range m.NestedType {
			addMsg(n)
		}
		for _, e := range m.EnumType {
			addEnum(e)
		}
	}
	for _, f := range img.File {
		for _, m := range f.MessageType {
			addMsg(m)
		}
		for _, e := range f.EnumType {
			addEnum(e)
		}
		for _, svc := range f.Service {
			for _, m := range svc.Method {
				s.methods[svc.Name+"."+m.Name] = true
			}
		}
	}
	return s
}

// reasonRow matches the first column of an errors.md table row: | `reason` or | `reason:<param>`.
var reasonRow = regexp.MustCompile("^\\| `([a-z_]+)(?::<[a-z]+>)?` \\|")

func loadErrorReasons(t *testing.T) map[string]bool {
	t.Helper()
	f, err := os.Open("../errors.md")
	if err != nil {
		t.Fatalf("open errors.md: %v", err)
	}
	defer func() { _ = f.Close() }()
	reasons := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if m := reasonRow.FindStringSubmatch(sc.Text()); m != nil {
			reasons[m[1]] = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan errors.md: %v", err)
	}
	return reasons
}

type requirement struct {
	line       int
	kind, name string
	target     string // superseded: the replacement
}

func loadRequired(t *testing.T) []requirement {
	t.Helper()
	f, err := os.Open("required.txt")
	if err != nil {
		t.Fatalf("open required.txt: %v", err)
	}
	defer func() { _ = f.Close() }()
	var reqs []requirement
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 2 {
			t.Fatalf("required.txt:%d: want <kind> <name> [source]", n)
		}
		r := requirement{line: n, kind: parts[0], name: parts[1]}
		if r.kind == "superseded" {
			if len(parts) < 4 || parts[2] != "->" {
				t.Fatalf("required.txt:%d: want superseded <old> -> <replacement>", n)
			}
			r.target = parts[3]
		}
		reqs = append(reqs, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan required.txt: %v", err)
	}
	return reqs
}

func eventCase(eventType string) string { return strings.ReplaceAll(eventType, ".", "_") }

func TestContractCoverage(t *testing.T) {
	s := loadSurface(t)
	reasons := loadErrorReasons(t)
	reqs := loadRequired(t)

	listedMethods := map[string]bool{}
	listedEvents := map[string]bool{}
	var missing []string
	miss := func(r requirement, what string) {
		missing = append(missing, fmt.Sprintf("required.txt:%d %s %s: %s", r.line, r.kind, r.name, what))
	}
	for _, r := range reqs {
		switch r.kind {
		case "method":
			listedMethods[r.name] = true
			if !s.methods[r.name] {
				miss(r, "no such RPC in the protos")
			}
		case "event":
			listedEvents[eventCase(r.name)] = true
			if !s.eventCases[eventCase(r.name)] {
				miss(r, "no Event.payload case "+eventCase(r.name))
			}
		case "error":
			if !reasons[r.name] {
				miss(r, "not listed in errors.md")
			}
		case "enum":
			if !s.enumValues[r.name] {
				miss(r, "no such enum value")
			}
		case "field":
			if !s.fields[r.name] {
				miss(r, "no such message field")
			}
		case "message":
			if !s.messages[r.name] {
				miss(r, "no such message")
			}
		case "superseded":
			if s.methods[r.name] || s.messages[r.name] {
				miss(r, "superseded name must not be defined")
			}
			if !s.methods[r.target] && !s.messages[r.target] {
				miss(r, "replacement "+r.target+" is not defined")
			}
		default:
			miss(r, "unknown kind")
		}
	}
	// Reverse check: the protos define no RPC or event type that the reviewed list does not name.
	for m := range s.methods {
		if !listedMethods[m] {
			missing = append(missing, "RPC "+m+" is defined but not listed in required.txt")
		}
	}
	for c := range s.eventCases {
		if !listedEvents[c] {
			missing = append(missing, "Event.payload case "+c+" is defined but not listed in required.txt")
		}
	}
	sort.Strings(missing)
	for _, m := range missing {
		t.Error(m)
	}
	t.Logf("checked %d requirements: %d methods, %d event types, %d error reasons in errors.md",
		len(reqs), len(s.methods), len(s.eventCases), len(reasons))
}
