package larkcli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RecordedInvocation captures one allowlisted command received by FakeBaseServer for assertions.
// Sensitive token values are stored only as presence/mode metadata (HasUserToken, HasBotToken) so
// test helpers never accidentally dump raw secrets in failure logs.
type RecordedInvocation struct {
	Command        string
	Args           []string
	Mode           IdentityMode
	Brand          string
	APIBase        string
	IdempotencyKey string
	HasUserToken   bool
	HasBotToken    bool
	UserTokenVal   string // exposed solely for exact token-routing assertions in unit tests
	BotTokenVal    string // exposed solely for exact token-routing assertions in unit tests
	At             time.Time
}

// SimulatedFailure causes the next matching invocation on FakeBaseServer to return a simulated error.
type SimulatedFailure struct {
	Command      string // empty matches all commands
	HTTPStatus   int
	FeishuCode   int
	Msg          string
	Stderr       string
	RetryAfterMs int64
	ExitCode     int
	Remaining    int // <= 0 means persistent until cleared; > 0 decrements per matching call
}

// FakeBaseServer is a concurrency-safe in-memory Feishu Base (Tables 9–14) server implementing
// larkcli.CommandRunner. It speaks the exact `lark-cli --format json` wire contract, enforces
// identity token routing, deduplicates writes by `--idempotency-key`, and supports direct remote
// edits to simulate concurrent Feishu Base edits in WP-126 acceptance tests.
type FakeBaseServer struct {
	mu      sync.Mutex
	clock   func() time.Time
	seq     atomic.Int64
	tables  map[string]map[string]*BaseRecord // key: appToken + "/" + tableID -> recordID -> record
	idem    map[string]CLIResponse            // idempotencyKey -> cached response
	history []RecordedInvocation
	fails   []*SimulatedFailure
	onRun   func(ctx context.Context, spec CommandSpec) error
}

var _ CommandRunner = (*FakeBaseServer)(nil)

// NewFakeBaseServer constructs an empty in-memory FakeBaseServer.
func NewFakeBaseServer(clock func() time.Time) *FakeBaseServer {
	if clock == nil {
		clock = time.Now
	}
	return &FakeBaseServer{
		clock:  clock,
		tables: make(map[string]map[string]*BaseRecord),
		idem:   make(map[string]CLIResponse),
	}
}

// SetRunHook installs an optional hook invoked before handling each Run call (e.g. to simulate hangs).
func (f *FakeBaseServer) SetRunHook(fn func(ctx context.Context, spec CommandSpec) error) {
	f.mu.Lock()
	f.onRun = fn
	f.mu.Unlock()
}

// InjectFailure appends a simulated failure rule evaluated in FIFO order.
func (f *FakeBaseServer) InjectFailure(rule SimulatedFailure) {
	f.mu.Lock()
	cp := rule
	f.fails = append(f.fails, &cp)
	f.mu.Unlock()
}

// ClearFailures removes all injected failure rules.
func (f *FakeBaseServer) ClearFailures() {
	f.mu.Lock()
	f.fails = nil
	f.mu.Unlock()
}

// Invocations returns a snapshot of all invocations received by FakeBaseServer.
func (f *FakeBaseServer) Invocations() []RecordedInvocation {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]RecordedInvocation, len(f.history))
	for i, h := range f.history {
		cp := h
		cp.Args = append([]string(nil), h.Args...)
		out[i] = cp
	}
	return out
}

// RemoteCreateRecord directly creates a record in the fake Feishu Base table (simulating a human
// creating a record inside Feishu UI).
func (f *FakeBaseServer) RemoteCreateRecord(appToken, tableID string, fields map[string]any) BaseRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	tbl := f.ensureTableLocked(appToken, tableID)
	recID := fmt.Sprintf("rec_%06d", f.seq.Add(1))
	rec := &BaseRecord{
		RecordID:  recID,
		Fields:    cloneFieldMap(fields),
		Revision:  1,
		UpdatedAt: f.clock().UTC().UnixMilli(),
	}
	tbl[recID] = rec
	return cloneBaseRecord(*rec)
}

// RemoteUpdateRecord directly patches fields of an existing record in the fake Feishu Base table
// (simulating a concurrent human edit inside Feishu UI).
func (f *FakeBaseServer) RemoteUpdateRecord(appToken, tableID, recordID string, patch map[string]any) (BaseRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tbl := f.ensureTableLocked(appToken, tableID)
	rec, ok := tbl[recordID]
	if !ok {
		return BaseRecord{}, fmt.Errorf("fake base: record %q not found in %s/%s", recordID, appToken, tableID)
	}
	for k, v := range patch {
		if v == nil {
			delete(rec.Fields, k)
		} else {
			rec.Fields[k] = deepCopyValue(v)
		}
	}
	rec.Revision++
	rec.UpdatedAt = f.clock().UTC().UnixMilli()
	return cloneBaseRecord(*rec), nil
}

// RemoteGetRecord reads one record directly from the fake Feishu Base table.
func (f *FakeBaseServer) RemoteGetRecord(appToken, tableID, recordID string) (BaseRecord, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tbl, ok := f.tables[tableKey(appToken, tableID)]
	if !ok {
		return BaseRecord{}, false
	}
	rec, ok := tbl[recordID]
	if !ok {
		return BaseRecord{}, false
	}
	return cloneBaseRecord(*rec), true
}

// RemoteListRecords returns all records currently stored in (appToken, tableID), sorted by RecordID.
func (f *FakeBaseServer) RemoteListRecords(appToken, tableID string) []BaseRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	tbl, ok := f.tables[tableKey(appToken, tableID)]
	if !ok {
		return nil
	}
	out := make([]BaseRecord, 0, len(tbl))
	for _, rec := range tbl {
		out = append(out, cloneBaseRecord(*rec))
	}
	slices.SortFunc(out, func(a, b BaseRecord) int {
		return strings.Compare(a.RecordID, b.RecordID)
	})
	return out
}

// Run implements CommandRunner.
func (f *FakeBaseServer) Run(ctx context.Context, spec CommandSpec) (CommandOutput, error) {
	f.mu.Lock()
	hook := f.onRun
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, spec); err != nil {
			return CommandOutput{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return CommandOutput{}, err
	}

	sub, flags := parseSpecArgs(spec.Args)
	cmdName := strings.Join(sub, ".")
	envMap := parseEnvSlice(spec.Env)

	mode := IdentityMode(flags["--as"])
	idemKey := flags["--idempotency-key"]
	if idemKey == "" {
		idemKey = envMap[EnvIdempotencyKey]
	}

	userTok := envMap[EnvUserAccessToken]
	botTok := envMap[EnvBotAccessToken]

	f.mu.Lock()
	f.history = append(f.history, RecordedInvocation{
		Command:        cmdName,
		Args:           append([]string(nil), spec.Args...),
		Mode:           mode,
		Brand:          envMap[EnvBrand],
		APIBase:        envMap[EnvAPIBase],
		IdempotencyKey: idemKey,
		HasUserToken:   userTok != "",
		HasBotToken:    botTok != "",
		UserTokenVal:   userTok,
		BotTokenVal:    botTok,
		At:             f.clock().UTC(),
	})

	// Check injected failure rules.
	if rule := f.popMatchingFailureLocked(cmdName); rule != nil {
		f.mu.Unlock()
		resp := CLIResponse{
			Code:         rule.FeishuCode,
			Msg:          rule.Msg,
			HTTPStatus:   rule.HTTPStatus,
			RetryAfterMs: rule.RetryAfterMs,
		}
		raw, _ := json.Marshal(resp)
		exitCode := rule.ExitCode
		if exitCode == 0 && (rule.HTTPStatus >= 400 || rule.FeishuCode != 0) {
			exitCode = 1
		}
		return CommandOutput{
			Stdout:   raw,
			Stderr:   []byte(rule.Stderr),
			ExitCode: exitCode,
		}, nil
	}
	f.mu.Unlock()

	// Verify identity token matches `--as`.
	switch mode {
	case IdentityUser:
		if userTok == "" || botTok != "" {
			return encodeErrorOutput(401, feishuCodeTokenInvalid, "invalid user token env for --as user")
		}
	case IdentityBot:
		if botTok == "" || userTok != "" {
			return encodeErrorOutput(401, feishuCodeTokenInvalid, "invalid bot token env for --as bot")
		}
	default:
		return encodeErrorOutput(400, 10003, "missing --as mode")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	// Honor idempotency key deduplication on mutating commands.
	if idemKey != "" {
		if prev, ok := f.idem[cmdName+":"+idemKey]; ok {
			raw, _ := json.Marshal(prev)
			return CommandOutput{Stdout: raw}, nil
		}
	}

	appToken := flags["--app-token"]
	tableID := flags["--table-id"]
	recordID := flags["--record-id"]

	var resp CLIResponse
	switch cmdName {
	case CmdBaseRecordList:
		tbl := f.ensureTableLocked(appToken, tableID)
		all := make([]BaseRecord, 0, len(tbl))
		for _, rec := range tbl {
			all = append(all, cloneBaseRecord(*rec))
		}
		slices.SortFunc(all, func(a, b BaseRecord) int {
			return strings.Compare(a.RecordID, b.RecordID)
		})
		pageSize := 100
		if ps, err := strconv.Atoi(flags["--page-size"]); err == nil && ps > 0 {
			pageSize = ps
		}
		offset := 0
		if pt := flags["--page-token"]; pt != "" {
			if off, err := strconv.Atoi(pt); err == nil && off >= 0 {
				offset = off
			}
		}
		if offset > len(all) {
			offset = len(all)
		}
		end := min(offset+pageSize, len(all))
		hasMore := end < len(all)
		nextToken := ""
		if hasMore {
			nextToken = strconv.Itoa(end)
		}
		data, _ := json.Marshal(BaseListResult{
			Records:       all[offset:end],
			HasMore:       hasMore,
			NextPageToken: nextToken,
		})
		resp = CLIResponse{Code: 0, Msg: "ok", HTTPStatus: 200, Data: data}

	case CmdBaseRecordGet:
		tbl := f.ensureTableLocked(appToken, tableID)
		rec, ok := tbl[recordID]
		if !ok {
			return encodeErrorOutput(404, 1254043, fmt.Sprintf("record %s not found", recordID))
		}
		data, _ := json.Marshal(map[string]any{"record": cloneBaseRecord(*rec)})
		resp = CLIResponse{Code: 0, Msg: "ok", HTTPStatus: 200, Data: data}

	case CmdBaseRecordCreate:
		var fields map[string]any
		if raw := flags["--fields"]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &fields); err != nil {
				return encodeErrorOutput(400, 10003, "invalid --fields json")
			}
		}
		tbl := f.ensureTableLocked(appToken, tableID)
		recID := fmt.Sprintf("rec_%06d", f.seq.Add(1))
		rec := &BaseRecord{
			RecordID:  recID,
			Fields:    cloneFieldMap(fields),
			Revision:  1,
			UpdatedAt: f.clock().UTC().UnixMilli(),
		}
		tbl[recID] = rec
		data, _ := json.Marshal(map[string]any{"record": cloneBaseRecord(*rec)})
		resp = CLIResponse{Code: 0, Msg: "ok", HTTPStatus: 200, Data: data}

	case CmdBaseRecordUpdate:
		var fields map[string]any
		if raw := flags["--fields"]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &fields); err != nil {
				return encodeErrorOutput(400, 10003, "invalid --fields json")
			}
		}
		tbl := f.ensureTableLocked(appToken, tableID)
		rec, ok := tbl[recordID]
		if !ok {
			return encodeErrorOutput(404, 1254043, fmt.Sprintf("record %s not found", recordID))
		}
		for k, v := range fields {
			if v == nil {
				delete(rec.Fields, k)
			} else {
				rec.Fields[k] = deepCopyValue(v)
			}
		}
		rec.Revision++
		rec.UpdatedAt = f.clock().UTC().UnixMilli()
		data, _ := json.Marshal(map[string]any{"record": cloneBaseRecord(*rec)})
		resp = CLIResponse{Code: 0, Msg: "ok", HTTPStatus: 200, Data: data}

	case CmdBaseRecordDelete:
		tbl := f.ensureTableLocked(appToken, tableID)
		delete(tbl, recordID)
		data, _ := json.Marshal(map[string]any{"deleted": true, "record_id": recordID})
		resp = CLIResponse{Code: 0, Msg: "ok", HTTPStatus: 200, Data: data}

	case CmdBoardCardMove:
		tbl := f.ensureTableLocked(appToken, tableID)
		rec, ok := tbl[recordID]
		if !ok {
			return encodeErrorOutput(404, 1254043, fmt.Sprintf("record %s not found", recordID))
		}
		if col := flags["--column"]; col != "" {
			rec.Fields["column"] = col
		}
		if sk := flags["--sort-key"]; sk != "" {
			rec.Fields["sort_key"] = sk
		}
		rec.Revision++
		rec.UpdatedAt = f.clock().UTC().UnixMilli()
		data, _ := json.Marshal(map[string]any{"record": cloneBaseRecord(*rec)})
		resp = CLIResponse{Code: 0, Msg: "ok", HTTPStatus: 200, Data: data}

	default:
		data, _ := json.Marshal(map[string]any{"ok": true, "command": cmdName})
		resp = CLIResponse{Code: 0, Msg: "ok", HTTPStatus: 200, Data: data}
	}

	if idemKey != "" {
		f.idem[cmdName+":"+idemKey] = resp
	}
	raw, _ := json.Marshal(resp)
	return CommandOutput{Stdout: raw}, nil
}

func (f *FakeBaseServer) popMatchingFailureLocked(cmdName string) *SimulatedFailure {
	for i, rule := range f.fails {
		if rule.Command != "" && rule.Command != cmdName {
			continue
		}
		cp := *rule
		if rule.Remaining > 0 {
			rule.Remaining--
			if rule.Remaining == 0 {
				f.fails = append(f.fails[:i], f.fails[i+1:]...)
			}
		}
		return &cp
	}
	return nil
}

func (f *FakeBaseServer) ensureTableLocked(appToken, tableID string) map[string]*BaseRecord {
	key := tableKey(appToken, tableID)
	tbl, ok := f.tables[key]
	if !ok {
		tbl = make(map[string]*BaseRecord)
		f.tables[key] = tbl
	}
	return tbl
}

func tableKey(appToken, tableID string) string {
	return appToken + "/" + tableID
}

func encodeErrorOutput(httpStatus, code int, msg string) (CommandOutput, error) {
	raw, _ := json.Marshal(CLIResponse{
		Code:       code,
		Msg:        msg,
		HTTPStatus: httpStatus,
	})
	return CommandOutput{Stdout: raw, ExitCode: 1}, nil
}

func parseSpecArgs(args []string) ([]string, map[string]string) {
	var sub []string
	flags := make(map[string]string)
	i := 0
	for i < len(args) && !strings.HasPrefix(args[i], "-") {
		sub = append(sub, args[i])
		i++
	}
	for i < len(args) {
		tok := args[i]
		if eq := strings.IndexByte(tok, '='); eq >= 0 {
			flags[tok[:eq]] = tok[eq+1:]
			i++
			continue
		}
		if i+1 < len(args) {
			flags[tok] = args[i+1]
			i += 2
			continue
		}
		flags[tok] = "true"
		i++
	}
	return sub, flags
}

func parseEnvSlice(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func cloneBaseRecord(r BaseRecord) BaseRecord {
	return BaseRecord{
		RecordID:  r.RecordID,
		Fields:    cloneFieldMap(r.Fields),
		Revision:  r.Revision,
		UpdatedAt: r.UpdatedAt,
	}
}

func cloneFieldMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		for k, val := range x {
			cp[k] = deepCopyValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, elem := range x {
			cp[i] = deepCopyValue(elem)
		}
		return cp
	case map[string]string:
		return maps.Clone(x)
	case []string:
		return slices.Clone(x)
	default:
		return v
	}
}
