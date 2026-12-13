package diagnostics

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	// defaultSymbolSearchWindow limits fuzzy symbol lookup when a symbol entry omits size.
	defaultSymbolSearchWindow uint64 = 0x1000
)

// Symbolicator performs purely local stack-trace symbolication by (platform, build)
// using build artifacts loaded from a local SymbolStore (zero third-party SDKs, zero outbound calls).
type Symbolicator struct {
	store  SymbolStore
	logger *slog.Logger
}

// NewSymbolicator creates a local-only Symbolicator backed by store.
func NewSymbolicator(store SymbolStore, logger *slog.Logger) *Symbolicator {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Symbolicator{
		store:  store,
		logger: logger,
	}
}

// Symbolicate resolves stack frames for (platform, build) using local build symbol maps.
// It returns the (possibly symbolicated) stack and whether at least one frame was resolved.
// Malformed artifacts or missing symbols never fail crash intake.
func (s *Symbolicator) Symbolicate(ctx context.Context, platform, build, stack string) (string, bool) {
	if s == nil || s.store == nil || strings.TrimSpace(stack) == "" {
		return stack, false
	}
	artifacts, err := s.store.LoadSymbols(ctx, platform, build)
	if err != nil {
		s.logger.Warn("diagnostics: load local symbols failed", "platform", platform, "build", build, "err", err)
		return stack, false
	}
	if len(artifacts) == 0 {
		return stack, false
	}

	cur := stack
	resolvedAny := false
	for _, art := range artifacts {
		if len(art.Data) == 0 {
			continue
		}
		var (
			next string
			ok   bool
			perr error
		)
		switch art.Format {
		case SymbolFormatProGuard:
			next, ok, perr = symbolicateProGuard(cur, art.Data)
		case SymbolFormatDSYM:
			next, ok, perr = symbolicateDSYM(cur, art.Data)
		case SymbolFormatPDB:
			next, ok, perr = symbolicatePDB(cur, art.Data)
		case SymbolFormatSourceMap:
			next, ok, perr = symbolicateSourceMap(cur, art.Data)
		default:
			continue
		}
		if perr != nil {
			s.logger.Warn("diagnostics: parse symbol artifact failed",
				"platform", platform, "build", build, "format", art.Format, "name", art.Name, "err", perr)
			continue
		}
		if ok {
			cur = next
			resolvedAny = true
		}
	}
	return cur, resolvedAny
}

// ---------- ProGuard / R8 mapping.txt symbolication (Android) ----------

type proguardMethod struct {
	obfStart  int
	obfEnd    int
	origStart int
	origEnd   int
	origClass string // optional cross-class inline override
	origName  string
}

type proguardMapping struct {
	classes map[string]string                      // obfClass -> origClass
	methods map[string]map[string][]proguardMethod // obfClass -> obfMethod -> candidates
}

var (
	rePGMethodLine = regexp.MustCompile(`^(?:(\d+):(\d+):)?\S+\s+([A-Za-z0-9_$.<>]+)\([^)]*\)(?::(\d+)(?::(\d+))?)?\s*->\s*(\S+)$`)
	reJavaFrame    = regexp.MustCompile(`^(\s*(?:at\s+)?)([A-Za-z0-9_$]+(?:\.[A-Za-z0-9_$]+)+)\.([A-Za-z0-9_$<>]+)\(([^():]*)(?::(\d+))?\)(.*)$`)
	reJavaExcHead  = regexp.MustCompile(`^([A-Za-z0-9_$]+(?:\.[A-Za-z0-9_$]+)+)(:\s*.*)?$`)
)

func parseProGuardMapping(data []byte) (*proguardMapping, error) {
	m := &proguardMapping{
		classes: make(map[string]string),
		methods: make(map[string]map[string][]proguardMethod),
	}
	var curObfClass string
	var curOrigClass string

	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for _, raw := range lines {
		if strings.TrimSpace(raw) == "" || strings.HasPrefix(strings.TrimSpace(raw), "#") {
			continue
		}
		isIndented := strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")
		trimmed := strings.TrimSpace(raw)
		if !isIndented {
			// Class mapping: "com.guildhall.state.ThreadReducer -> a.b.c:"
			if !strings.HasSuffix(trimmed, ":") {
				continue
			}
			body := strings.TrimSuffix(trimmed, ":")
			parts := strings.SplitN(body, "->", 2)
			if len(parts) != 2 {
				continue
			}
			orig := strings.TrimSpace(parts[0])
			obf := strings.TrimSpace(parts[1])
			if orig == "" || obf == "" {
				continue
			}
			m.classes[obf] = orig
			curObfClass = obf
			curOrigClass = orig
			continue
		}

		if curObfClass == "" {
			continue
		}
		// Method mapping lines contain '('; field mappings do not.
		if !strings.Contains(trimmed, "(") {
			continue
		}
		matches := rePGMethodLine.FindStringSubmatch(trimmed)
		if matches == nil {
			continue
		}
		entry := proguardMethod{
			origClass: curOrigClass,
			origName:  matches[3],
		}
		if dot := strings.LastIndex(entry.origName, "."); dot > 0 {
			entry.origClass = entry.origName[:dot]
			entry.origName = entry.origName[dot+1:]
		}
		if matches[1] != "" {
			entry.obfStart, _ = strconv.Atoi(matches[1])
			entry.obfEnd, _ = strconv.Atoi(matches[2])
		}
		if matches[4] != "" {
			entry.origStart, _ = strconv.Atoi(matches[4])
			if matches[5] != "" {
				entry.origEnd, _ = strconv.Atoi(matches[5])
			} else {
				entry.origEnd = entry.origStart
			}
		}
		obfName := matches[6]
		if m.methods[curObfClass] == nil {
			m.methods[curObfClass] = make(map[string][]proguardMethod)
		}
		m.methods[curObfClass][obfName] = append(m.methods[curObfClass][obfName], entry)
	}
	if len(m.classes) == 0 {
		return nil, fmt.Errorf("no class mappings found in proguard mapping")
	}
	return m, nil
}

func symbolicateProGuard(stack string, mappingData []byte) (string, bool, error) {
	m, err := parseProGuardMapping(mappingData)
	if err != nil {
		return stack, false, err
	}
	lines := strings.Split(strings.ReplaceAll(stack, "\r\n", "\n"), "\n")
	resolved := false

	for i, line := range lines {
		if matches := reJavaFrame.FindStringSubmatch(line); matches != nil {
			prefix := matches[1]
			obfClass := matches[2]
			obfMethod := matches[3]
			srcFile := matches[4]
			lineStr := matches[5]
			suffix := matches[6]

			origClass, ok := m.classes[obfClass]
			if !ok {
				continue
			}

			origMethod := obfMethod
			resolvedClass := origClass
			lineNum := 0
			if lineStr != "" {
				lineNum, _ = strconv.Atoi(lineStr)
			}
			mappedLine := lineNum

			if classMethods := m.methods[obfClass]; classMethods != nil {
				if cands := classMethods[obfMethod]; len(cands) > 0 {
					chosen := pickProGuardMethod(cands, lineNum)
					origMethod = chosen.origName
					if chosen.origClass != "" {
						resolvedClass = chosen.origClass
					}
					if lineNum > 0 && chosen.origStart > 0 {
						if chosen.obfStart > 0 && chosen.origEnd > chosen.origStart {
							mappedLine = chosen.origStart + (lineNum - chosen.obfStart)
						} else {
							mappedLine = chosen.origStart
						}
					} else if chosen.origStart > 0 {
						mappedLine = chosen.origStart
					}
				}
			}

			outFile := deriveJavaSourceFile(resolvedClass, srcFile)
			loc := outFile
			if mappedLine > 0 {
				loc = fmt.Sprintf("%s:%d", outFile, mappedLine)
			}
			lines[i] = fmt.Sprintf("%s%s.%s(%s)%s", prefix, resolvedClass, origMethod, loc, suffix)
			resolved = true
			continue
		}

		// Also deobfuscate top-level exception class names ("a.b.e: ...").
		if matches := reJavaExcHead.FindStringSubmatch(strings.TrimSpace(line)); matches != nil {
			if origClass, ok := m.classes[matches[1]]; ok {
				lines[i] = origClass + matches[2]
				resolved = true
			}
		}
	}

	if !resolved {
		return stack, false, nil
	}
	return strings.Join(lines, "\n"), true, nil
}

func pickProGuardMethod(cands []proguardMethod, lineNum int) proguardMethod {
	if lineNum > 0 {
		for _, c := range cands {
			if c.obfStart > 0 && lineNum >= c.obfStart && lineNum <= c.obfEnd {
				return c
			}
		}
	}
	return cands[0]
}

func deriveJavaSourceFile(origClass, existingFile string) string {
	// Preserve meaningful non-obfuscated source filenames (e.g. ThreadReducer.kt).
	if existingFile != "" &&
		existingFile != "SourceFile" &&
		existingFile != "Unknown Source" &&
		len(existingFile) > 6 &&
		!strings.HasPrefix(existingFile, "a.") {
		return existingFile
	}
	simple := origClass
	if dot := strings.LastIndex(simple, "."); dot >= 0 {
		simple = simple[dot+1:]
	}
	if dollar := strings.Index(simple, "$"); dollar > 0 {
		simple = simple[:dollar]
	}
	if simple == "" {
		return existingFile
	}
	return simple + ".java"
}

// ---------- Apple dSYM symbol map symbolication (macOS / iOS / iPadOS / tvOS) ----------

type dsymMapJSON struct {
	Image       string            `json:"image"`
	UUID        string            `json:"uuid,omitempty"`
	BaseAddress string            `json:"base_address,omitempty"`
	Symbols     []dsymSymbolEntry `json:"symbols"`
}

type dsymSymbolEntry struct {
	Address string  `json:"address,omitempty"`
	Offset  *uint64 `json:"offset,omitempty"`
	Size    uint64  `json:"size,omitempty"`
	Name    string  `json:"name"`
	File    string  `json:"file,omitempty"`
	Line    int     `json:"line,omitempty"`
}

type addrSymbol struct {
	image   string
	address uint64
	hasAddr bool
	offset  uint64
	hasOff  bool
	size    uint64
	name    string
	file    string
	line    int
}

type dsymTable struct {
	image       string
	baseAddress uint64
	byOffset    []addrSymbol
	byAddress   []addrSymbol
}

var (
	// Matches Apple crash frames such as:
	//   "0   GuildHallMac   0x0000000104a2b140 0x104a00000 + 176448"
	//   "0   GuildHallMac   0x0000000104a2b140 0x104a00000 + 0x2b140"
	//   "0   GuildHallMac   0x000000010002b140 ???"
	reAppleFrameBaseOff = regexp.MustCompile(`^(\s*\d+\s+)(\S+)(\s+)(0[xX][0-9a-fA-F]+)(\s+)(0[xX][0-9a-fA-F]+)\s*\+\s*(0[xX][0-9a-fA-F]+|\d+)\s*$`)
	reAppleFrameDirect  = regexp.MustCompile(`^(\s*\d+\s+)(\S+)(\s+)(0[xX][0-9a-fA-F]+)(?:\s+\?\?\?|\s+<unknown>)?\s*$`)
	reTextSymLoc        = regexp.MustCompile(`^(.*?)\s*\(([^():]+):(\d+)\)\s*$`)
)

func parseDSYMTable(data []byte) (*dsymTable, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, fmt.Errorf("empty dsym map")
	}
	tbl := &dsymTable{}
	if strings.HasPrefix(trimmed, "{") {
		var doc dsymMapJSON
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("decode dsym json: %w", err)
		}
		tbl.image = strings.TrimSpace(doc.Image)
		if doc.BaseAddress != "" {
			if base, err := parseUintAuto(doc.BaseAddress); err == nil {
				tbl.baseAddress = base
			}
		}
		for _, s := range doc.Symbols {
			if strings.TrimSpace(s.Name) == "" {
				continue
			}
			entry := addrSymbol{
				image: tbl.image,
				size:  s.Size,
				name:  strings.TrimSpace(s.Name),
				file:  strings.TrimSpace(s.File),
				line:  s.Line,
			}
			if s.Address != "" {
				if addr, err := parseUintAuto(s.Address); err == nil {
					entry.address = addr
					entry.hasAddr = true
				}
			}
			if s.Offset != nil {
				entry.offset = *s.Offset
				entry.hasOff = true
			} else if entry.hasAddr && tbl.baseAddress > 0 && entry.address >= tbl.baseAddress {
				entry.offset = entry.address - tbl.baseAddress
				entry.hasOff = true
			}
			if entry.hasOff {
				tbl.byOffset = append(tbl.byOffset, entry)
			}
			if entry.hasAddr {
				tbl.byAddress = append(tbl.byAddress, entry)
			}
		}
	} else {
		// Text map format:
		//   "<hex_offset> <symbol_name> (<file>:<line>)"
		//   "<image> <hex_offset> <symbol_name> (<file>:<line>)"
		for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			var img, addrToken, rest string
			if _, err := parseUintAuto(fields[0]); err == nil {
				addrToken = fields[0]
				rest = strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
			} else if len(fields) >= 3 {
				if _, err := parseUintAuto(fields[1]); err == nil {
					img = fields[0]
					addrToken = fields[1]
					afterImg := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
					rest = strings.TrimSpace(strings.TrimPrefix(afterImg, fields[1]))
				} else {
					continue
				}
			} else {
				continue
			}
			val, err := parseUintAuto(addrToken)
			if err != nil || rest == "" {
				continue
			}
			name, file, lineNum := splitSymbolLoc(rest)
			entry := addrSymbol{
				image:   img,
				address: val,
				hasAddr: true,
				offset:  val,
				hasOff:  true,
				name:    name,
				file:    file,
				line:    lineNum,
			}
			tbl.byOffset = append(tbl.byOffset, entry)
			tbl.byAddress = append(tbl.byAddress, entry)
		}
	}

	if len(tbl.byOffset) == 0 && len(tbl.byAddress) == 0 {
		return nil, fmt.Errorf("no symbols found in dsym map")
	}
	sort.Slice(tbl.byOffset, func(i, j int) bool { return tbl.byOffset[i].offset < tbl.byOffset[j].offset })
	sort.Slice(tbl.byAddress, func(i, j int) bool { return tbl.byAddress[i].address < tbl.byAddress[j].address })
	return tbl, nil
}

func symbolicateDSYM(stack string, data []byte) (string, bool, error) {
	tbl, err := parseDSYMTable(data)
	if err != nil {
		return stack, false, err
	}
	lines := strings.Split(strings.ReplaceAll(stack, "\r\n", "\n"), "\n")
	resolved := false

	for i, line := range lines {
		if m := reAppleFrameBaseOff.FindStringSubmatch(line); m != nil {
			prefix, image, sp1, pcStr, sp2, _, offStr := m[1], m[2], m[3], m[4], m[5], m[6], m[7]
			off, err := parseUintAuto(offStr)
			if err != nil {
				continue
			}
			sym, delta, ok := tbl.lookupOffset(image, off)
			if !ok {
				if pc, perr := parseUintAuto(pcStr); perr == nil {
					sym, delta, ok = tbl.lookupAddress(image, pc)
				}
			}
			if !ok {
				continue
			}
			lines[i] = fmt.Sprintf("%s%s%s%s%s%s", prefix, image, sp1, pcStr, sp2, formatAppleResolvedSymbol(sym, delta))
			resolved = true
			continue
		}
		if m := reAppleFrameDirect.FindStringSubmatch(line); m != nil {
			prefix, image, sp1, pcStr := m[1], m[2], m[3], m[4]
			pc, err := parseUintAuto(pcStr)
			if err != nil {
				continue
			}
			sym, delta, ok := tbl.lookupAddress(image, pc)
			if !ok {
				sym, delta, ok = tbl.lookupOffset(image, pc)
			}
			if !ok {
				continue
			}
			lines[i] = fmt.Sprintf("%s%s%s%s %s", prefix, image, sp1, pcStr, formatAppleResolvedSymbol(sym, delta))
			resolved = true
		}
	}
	if !resolved {
		return stack, false, nil
	}
	return strings.Join(lines, "\n"), true, nil
}

func (t *dsymTable) lookupOffset(image string, offset uint64) (addrSymbol, uint64, bool) {
	return lookupSymbolByValue(t.byOffset, image, offset, func(s addrSymbol) uint64 { return s.offset })
}

func (t *dsymTable) lookupAddress(image string, addr uint64) (addrSymbol, uint64, bool) {
	return lookupSymbolByValue(t.byAddress, image, addr, func(s addrSymbol) uint64 { return s.address })
}

func formatAppleResolvedSymbol(sym addrSymbol, delta uint64) string {
	out := sym.name
	if delta > 0 {
		out = fmt.Sprintf("%s + %d", out, delta)
	}
	if sym.file != "" {
		if sym.line > 0 {
			out = fmt.Sprintf("%s (%s:%d)", out, sym.file, sym.line)
		} else {
			out = fmt.Sprintf("%s (%s)", out, sym.file)
		}
	}
	return out
}

// ---------- Windows PDB symbol map symbolication ----------

type pdbMapJSON struct {
	Module      string           `json:"module"`
	GUID        string           `json:"guid,omitempty"`
	BaseAddress string           `json:"base_address,omitempty"`
	Symbols     []pdbSymbolEntry `json:"symbols"`
}

type pdbSymbolEntry struct {
	RVA  string `json:"rva"`
	Size uint64 `json:"size,omitempty"`
	Name string `json:"name"`
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
}

type pdbTable struct {
	module      string
	baseAddress uint64
	byRVA       []addrSymbol
}

var (
	// Matches Windows raw frames such as:
	//   "GuildHall.exe!0x12a0"
	//   "GuildHall.exe!+0x12a0"
	//   "GuildHall.exe+0x12a0"
	//   "   at GuildHall.dll!0x00000001400012a0"
	reWindowsFrame = regexp.MustCompile(`^(\s*(?:(?:#?\d+\s+)|(?:at\s+))?)([A-Za-z0-9_.-]+\.(?:exe|dll|EXE|DLL))(?:!\+|!|\+)(0[xX][0-9a-fA-F]+)(.*)$`)
)

func parsePDBTable(data []byte) (*pdbTable, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, fmt.Errorf("empty pdb map")
	}
	tbl := &pdbTable{}
	if strings.HasPrefix(trimmed, "{") {
		var doc pdbMapJSON
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("decode pdb json: %w", err)
		}
		tbl.module = strings.TrimSpace(doc.Module)
		if doc.BaseAddress != "" {
			if base, err := parseUintAuto(doc.BaseAddress); err == nil {
				tbl.baseAddress = base
			}
		}
		for _, s := range doc.Symbols {
			if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.RVA) == "" {
				continue
			}
			rva, err := parseUintAuto(s.RVA)
			if err != nil {
				continue
			}
			tbl.byRVA = append(tbl.byRVA, addrSymbol{
				image:  tbl.module,
				offset: rva,
				hasOff: true,
				size:   s.Size,
				name:   strings.TrimSpace(s.Name),
				file:   strings.TrimSpace(s.File),
				line:   s.Line,
			})
		}
	} else {
		for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			var mod, rvaTok, rest string
			if _, err := parseUintAuto(fields[0]); err == nil {
				rvaTok = fields[0]
				rest = strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
			} else if len(fields) >= 3 {
				if _, err := parseUintAuto(fields[1]); err == nil {
					mod = fields[0]
					rvaTok = fields[1]
					afterMod := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
					rest = strings.TrimSpace(strings.TrimPrefix(afterMod, fields[1]))
				} else {
					continue
				}
			} else {
				continue
			}
			rva, err := parseUintAuto(rvaTok)
			if err != nil || rest == "" {
				continue
			}
			name, file, lineNum := splitSymbolLoc(rest)
			tbl.byRVA = append(tbl.byRVA, addrSymbol{
				image:  mod,
				offset: rva,
				hasOff: true,
				name:   name,
				file:   file,
				line:   lineNum,
			})
		}
	}
	if len(tbl.byRVA) == 0 {
		return nil, fmt.Errorf("no symbols found in pdb map")
	}
	sort.Slice(tbl.byRVA, func(i, j int) bool { return tbl.byRVA[i].offset < tbl.byRVA[j].offset })
	return tbl, nil
}

func symbolicatePDB(stack string, data []byte) (string, bool, error) {
	tbl, err := parsePDBTable(data)
	if err != nil {
		return stack, false, err
	}
	lines := strings.Split(strings.ReplaceAll(stack, "\r\n", "\n"), "\n")
	resolved := false

	for i, line := range lines {
		m := reWindowsFrame.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		prefix, mod, addrStr, tail := m[1], m[2], m[3], m[4]
		val, err := parseUintAuto(addrStr)
		if err != nil {
			continue
		}
		rva := val
		if tbl.baseAddress > 0 && val >= tbl.baseAddress {
			rva = val - tbl.baseAddress
		}
		sym, delta, ok := lookupSymbolByValue(tbl.byRVA, mod, rva, func(s addrSymbol) uint64 { return s.offset })
		if !ok {
			continue
		}
		resolvedStr := fmt.Sprintf("%s!%s", mod, sym.name)
		if delta > 0 {
			resolvedStr = fmt.Sprintf("%s+0x%x", resolvedStr, delta)
		}
		if sym.file != "" {
			if sym.line > 0 {
				resolvedStr = fmt.Sprintf("%s (%s:%d)", resolvedStr, sym.file, sym.line)
			} else {
				resolvedStr = fmt.Sprintf("%s (%s)", resolvedStr, sym.file)
			}
		}
		lines[i] = prefix + resolvedStr + tail
		resolved = true
	}
	if !resolved {
		return stack, false, nil
	}
	return strings.Join(lines, "\n"), true, nil
}

// ---------- H5 JS Source Map symbolication ----------

type sourceMapJSON struct {
	Version  int              `json:"version"`
	File     string           `json:"file"`
	Bundle   string           `json:"bundle"`
	Sources  []string         `json:"sources"`
	Names    []string         `json:"names"`
	Mappings string           `json:"mappings"`
	Entries  []sourceMapEntry `json:"entries"`
}

type sourceMapEntry struct {
	GenLine  int    `json:"gen_line"`
	GenCol   int    `json:"gen_col"`
	Source   string `json:"source"`
	OrigLine int    `json:"orig_line"`
	OrigCol  int    `json:"orig_col"`
	Name     string `json:"name"`
}

var (
	// Matches JS stack lines:
	//   "    at renderThread (https://example.com/assets/app.js:1:4821)"
	//   "    at app.js:1:4821"
	reJSFrameWithFn = regexp.MustCompile(`^(\s*at\s+)([^\s(]+)\s+\(([^()]+?):(\d+):(\d+)\)\s*$`)
	reJSFrameBare   = regexp.MustCompile(`^(\s*at\s+)([^\s()]+?):(\d+):(\d+)\s*$`)
)

func parseSourceMap(data []byte) (string, []sourceMapEntry, error) {
	var doc sourceMapJSON
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", nil, fmt.Errorf("decode source map json: %w", err)
	}
	bundle := strings.TrimSpace(doc.Bundle)
	if bundle == "" {
		bundle = strings.TrimSpace(doc.File)
	}
	if len(doc.Entries) > 0 {
		return bundle, doc.Entries, nil
	}
	if doc.Mappings == "" {
		return "", nil, fmt.Errorf("source map contains no mappings")
	}
	entries, err := decodeVLQMappings(doc.Mappings, doc.Sources, doc.Names)
	if err != nil {
		return "", nil, err
	}
	return bundle, entries, nil
}

func symbolicateSourceMap(stack string, data []byte) (string, bool, error) {
	bundle, entries, err := parseSourceMap(data)
	if err != nil {
		return stack, false, err
	}
	if len(entries) == 0 {
		return stack, false, nil
	}
	lines := strings.Split(strings.ReplaceAll(stack, "\r\n", "\n"), "\n")
	resolved := false

	for i, line := range lines {
		if m := reJSFrameWithFn.FindStringSubmatch(line); m != nil {
			prefix, fnName, loc, lStr, cStr := m[1], m[2], m[3], m[4], m[5]
			if bundle != "" && !strings.HasSuffix(loc, bundle) {
				continue
			}
			gl, _ := strconv.Atoi(lStr)
			gc, _ := strconv.Atoi(cStr)
			if e, ok := lookupSourceMapEntry(entries, gl, gc); ok {
				name := e.Name
				if name == "" {
					name = fnName
				}
				lines[i] = fmt.Sprintf("%s%s (%s:%d:%d)", prefix, name, e.Source, e.OrigLine, e.OrigCol)
				resolved = true
			}
			continue
		}
		if m := reJSFrameBare.FindStringSubmatch(line); m != nil {
			prefix, loc, lStr, cStr := m[1], m[2], m[3], m[4]
			if bundle != "" && !strings.HasSuffix(loc, bundle) {
				continue
			}
			gl, _ := strconv.Atoi(lStr)
			gc, _ := strconv.Atoi(cStr)
			if e, ok := lookupSourceMapEntry(entries, gl, gc); ok {
				if e.Name != "" {
					lines[i] = fmt.Sprintf("%s%s (%s:%d:%d)", prefix, e.Name, e.Source, e.OrigLine, e.OrigCol)
				} else {
					lines[i] = fmt.Sprintf("%s%s:%d:%d", prefix, e.Source, e.OrigLine, e.OrigCol)
				}
				resolved = true
			}
		}
	}
	if !resolved {
		return stack, false, nil
	}
	return strings.Join(lines, "\n"), true, nil
}

func lookupSourceMapEntry(entries []sourceMapEntry, genLine, genCol int) (sourceMapEntry, bool) {
	var best sourceMapEntry
	found := false
	for _, e := range entries {
		if e.GenLine != genLine {
			continue
		}
		if e.GenCol == genCol {
			return e, true
		}
		if e.GenCol <= genCol && (!found || e.GenCol > best.GenCol) {
			best = e
			found = true
		}
	}
	return best, found
}

const vlqAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

func decodeVLQMappings(mappings string, sources, names []string) ([]sourceMapEntry, error) {
	var out []sourceMapEntry
	var srcIdx, origLine, origCol, nameIdx int

	genLines := strings.Split(mappings, ";")
	for lineIdx, segList := range genLines {
		if segList == "" {
			continue
		}
		genCol := 0
		for _, seg := range strings.Split(segList, ",") {
			if seg == "" {
				continue
			}
			vals, err := decodeVLQSegment(seg)
			if err != nil {
				return nil, err
			}
			if len(vals) < 1 {
				continue
			}
			genCol += vals[0]
			if len(vals) >= 4 {
				srcIdx += vals[1]
				origLine += vals[2]
				origCol += vals[3]
				e := sourceMapEntry{
					GenLine:  lineIdx + 1,
					GenCol:   genCol + 1,
					OrigLine: origLine + 1,
					OrigCol:  origCol + 1,
				}
				if srcIdx >= 0 && srcIdx < len(sources) {
					e.Source = sources[srcIdx]
				}
				if len(vals) >= 5 {
					nameIdx += vals[4]
					if nameIdx >= 0 && nameIdx < len(names) {
						e.Name = names[nameIdx]
					}
				}
				out = append(out, e)
			}
		}
	}
	return out, nil
}

func decodeVLQSegment(seg string) ([]int, error) {
	var vals []int
	i := 0
	for i < len(seg) {
		var result, shift int
		for {
			if i >= len(seg) {
				return nil, fmt.Errorf("truncated vlq segment")
			}
			digit := strings.IndexByte(vlqAlphabet, seg[i])
			if digit < 0 {
				return nil, fmt.Errorf("invalid base64-vlq char %q", seg[i])
			}
			i++
			continuation := digit & 32
			result += (digit & 31) << shift
			shift += 5
			if continuation == 0 {
				break
			}
		}
		neg := result&1 == 1
		v := result >> 1
		if neg {
			v = -v
		}
		vals = append(vals, v)
	}
	return vals, nil
}

// ---------- shared lookup helpers ----------

func lookupSymbolByValue(sorted []addrSymbol, image string, target uint64, keyFn func(addrSymbol) uint64) (addrSymbol, uint64, bool) {
	if len(sorted) == 0 {
		return addrSymbol{}, 0, false
	}
	// Binary search for the last entry with key <= target.
	idx := sort.Search(len(sorted), func(i int) bool {
		return keyFn(sorted[i]) > target
	}) - 1
	for i := idx; i >= 0; i-- {
		cand := sorted[i]
		if cand.image != "" && image != "" && !strings.EqualFold(cand.image, image) {
			continue
		}
		base := keyFn(cand)
		delta := target - base
		limit := cand.size
		if limit == 0 {
			limit = defaultSymbolSearchWindow
		}
		if delta < limit || delta == 0 {
			return cand, delta, true
		}
		return addrSymbol{}, 0, false
	}
	return addrSymbol{}, 0, false
}

func parseUintAuto(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return strconv.ParseUint(s[2:], 16, 64)
	}
	return strconv.ParseUint(s, 10, 64)
}

func splitSymbolLoc(raw string) (name, file string, line int) {
	if m := reTextSymLoc.FindStringSubmatch(raw); m != nil {
		n, _ := strconv.Atoi(m[3])
		return strings.TrimSpace(m[1]), strings.TrimSpace(m[2]), n
	}
	return strings.TrimSpace(raw), "", 0
}
