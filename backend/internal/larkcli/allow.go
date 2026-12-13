package larkcli

import (
	"fmt"
	"slices"
	"strings"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
)

// IdentityMode controls whether `lark-cli` runs `--as user` (human-authored changes using the
// member's Feishu user access token) or `--as bot` (Guild Hall system progress/status mirror
// fields using the app's tenant access token). See Dev Plan §13, §3.4 `larkcli`, Master Plan C25.
type IdentityMode string

const (
	// IdentityUser executes `lark-cli ... --as user` with the initiating member's brokered user token.
	IdentityUser IdentityMode = "user"
	// IdentityBot executes `lark-cli ... --as bot` with Guild Hall's bot tenant access token.
	IdentityBot IdentityMode = "bot"
)

// Valid reports whether m is IdentityUser or IdentityBot.
func (m IdentityMode) Valid() bool {
	return m == IdentityUser || m == IdentityBot
}

// AllowedCommand describes a single allowlisted `lark-cli` subcommand (Master Plan C25:
// "allowlist in internal/larkcli/allow.go").
type AllowedCommand struct {
	// Name is the canonical dotted identifier used for metrics (`guild_larkcli_seconds{cmd}`).
	Name string
	// Subcommand is the exact leading argv sequence (e.g. ["base", "record", "create"]).
	Subcommand []string
	// Family is the Feishu API rate-limit family charged in the hub-wide RateLimiter.
	Family feishu.APIFamily
	// Mutating reports whether the subcommand modifies remote Feishu state.
	Mutating bool
	// AllowedModes lists the permitted IdentityMode values (`user`, `bot`).
	AllowedModes []IdentityMode
	// AllowedFlags enumerates the exact CLI flags accepted for this command (excluding the
	// wrapper-managed flags `--as`, `--brand`, `--format`, `--idempotency-key`).
	AllowedFlags map[string]bool
	// JSONFlags lists flags whose values are JSON payloads (validated for NUL/control bytes
	// rather than shell metacharacters since JSON strings may legitimately contain `$` or `&`
	// and argv is never passed through a shell).
	JSONFlags map[string]bool
}

// SupportsMode reports whether cmd may run under mode.
func (c AllowedCommand) SupportsMode(mode IdentityMode) bool {
	return slices.Contains(c.AllowedModes, mode)
}

// Canonical allowlisted command names.
const (
	CmdBaseRecordList        = "base.record.list"
	CmdBaseRecordGet         = "base.record.get"
	CmdBaseRecordCreate      = "base.record.create"
	CmdBaseRecordUpdate      = "base.record.update"
	CmdBaseRecordDelete      = "base.record.delete"
	CmdBaseRecordBatchCreate = "base.record.batch-create"
	CmdBaseRecordBatchUpdate = "base.record.batch-update"
	CmdBaseTableList         = "base.table.list"
	CmdBaseFieldList         = "base.field.list"

	CmdTaskList   = "task.list"
	CmdTaskGet    = "task.get"
	CmdTaskCreate = "task.create"
	CmdTaskUpdate = "task.update"

	CmdApprovalGet    = "approval.get"
	CmdApprovalList   = "approval.list"
	CmdApprovalCreate = "approval.create"

	CmdDocGet    = "doc.get"
	CmdDocCreate = "doc.create"
	CmdDocUpdate = "doc.update"

	CmdBoardList     = "board.list"
	CmdBoardCardMove = "board.card.move"
)

var (
	bothModes = []IdentityMode{IdentityUser, IdentityBot}
	userOnly  = []IdentityMode{IdentityUser}
)

// forbiddenCredentialFlags are ALWAYS refused in argv so tokens and secrets can never leak via
// `ps`, crash dumps, command logs, or audit entries. Tokens are injected solely via isolated child
// process environment variables.
var forbiddenCredentialFlags = map[string]bool{
	"-t":                    true,
	"--token":               true,
	"--access-token":        true,
	"--user-access-token":   true,
	"--tenant-access-token": true,
	"--bot-token":           true,
	"--app-secret":          true,
	"--secret":              true,
	"--authorization":       true,
	"--cookie":              true,
	"--password":            true,
	"--api-key":             true,
}

// allowlist is the hard-coded, immutable set of permitted `lark-cli` sync subcommands
// (Master Plan Part 20 C25, Dev Plan §13, §3.4 `larkcli`).
var allowlist = []AllowedCommand{
	// Feishu Base (Bitable) — Tables 9–14 mirrors & backlog sync
	{
		Name:         CmdBaseRecordList,
		Subcommand:   []string{"base", "record", "list"},
		Family:       feishu.FamilyBitable,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--view-id", "--filter", "--page-token", "--page-size"),
		JSONFlags:    flagSet("--filter"),
	},
	{
		Name:         CmdBaseRecordGet,
		Subcommand:   []string{"base", "record", "get"},
		Family:       feishu.FamilyBitable,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--record-id"),
	},
	{
		Name:         CmdBaseRecordCreate,
		Subcommand:   []string{"base", "record", "create"},
		Family:       feishu.FamilyBitable,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--fields"),
		JSONFlags:    flagSet("--fields"),
	},
	{
		Name:         CmdBaseRecordUpdate,
		Subcommand:   []string{"base", "record", "update"},
		Family:       feishu.FamilyBitable,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--record-id", "--fields"),
		JSONFlags:    flagSet("--fields"),
	},
	{
		Name:         CmdBaseRecordDelete,
		Subcommand:   []string{"base", "record", "delete"},
		Family:       feishu.FamilyBitable,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--record-id"),
	},
	{
		Name:         CmdBaseRecordBatchCreate,
		Subcommand:   []string{"base", "record", "batch-create"},
		Family:       feishu.FamilyBitable,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--records"),
		JSONFlags:    flagSet("--records"),
	},
	{
		Name:         CmdBaseRecordBatchUpdate,
		Subcommand:   []string{"base", "record", "batch-update"},
		Family:       feishu.FamilyBitable,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--records"),
		JSONFlags:    flagSet("--records"),
	},
	{
		Name:         CmdBaseTableList,
		Subcommand:   []string{"base", "table", "list"},
		Family:       feishu.FamilyBitable,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--page-token", "--page-size"),
	},
	{
		Name:         CmdBaseFieldList,
		Subcommand:   []string{"base", "field", "list"},
		Family:       feishu.FamilyBitable,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--page-token", "--page-size"),
	},

	// Feishu Tasks sync
	{
		Name:         CmdTaskList,
		Subcommand:   []string{"task", "list"},
		Family:       feishu.FamilyIM,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--tasklist-id", "--completed", "--page-token", "--page-size"),
	},
	{
		Name:         CmdTaskGet,
		Subcommand:   []string{"task", "get"},
		Family:       feishu.FamilyIM,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--task-id"),
	},
	{
		Name:         CmdTaskCreate,
		Subcommand:   []string{"task", "create"},
		Family:       feishu.FamilyIM,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--tasklist-id", "--payload"),
		JSONFlags:    flagSet("--payload"),
	},
	{
		Name:         CmdTaskUpdate,
		Subcommand:   []string{"task", "update"},
		Family:       feishu.FamilyIM,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--task-id", "--payload"),
		JSONFlags:    flagSet("--payload"),
	},

	// Feishu Approvals sync (red-line status checks & requests; Chairman decides in Feishu)
	{
		Name:         CmdApprovalGet,
		Subcommand:   []string{"approval", "get"},
		Family:       feishu.FamilyApproval,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--instance-code"),
	},
	{
		Name:         CmdApprovalList,
		Subcommand:   []string{"approval", "list"},
		Family:       feishu.FamilyApproval,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--approval-code", "--status", "--page-token", "--page-size"),
	},
	{
		Name:         CmdApprovalCreate,
		Subcommand:   []string{"approval", "create"},
		Family:       feishu.FamilyApproval,
		Mutating:     true,
		AllowedModes: userOnly,
		AllowedFlags: flagSet("--approval-code", "--payload"),
		JSONFlags:    flagSet("--payload"),
	},

	// Feishu Stage Docs sync
	{
		Name:         CmdDocGet,
		Subcommand:   []string{"doc", "get"},
		Family:       feishu.FamilyDoc,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--doc-id"),
	},
	{
		Name:         CmdDocCreate,
		Subcommand:   []string{"doc", "create"},
		Family:       feishu.FamilyDoc,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--folder-token", "--payload"),
		JSONFlags:    flagSet("--payload"),
	},
	{
		Name:         CmdDocUpdate,
		Subcommand:   []string{"doc", "update"},
		Family:       feishu.FamilyDoc,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--doc-id", "--payload"),
		JSONFlags:    flagSet("--payload"),
	},

	// Feishu Kanban / Board sync
	{
		Name:         CmdBoardList,
		Subcommand:   []string{"board", "list"},
		Family:       feishu.FamilyBitable,
		Mutating:     false,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--view-id"),
	},
	{
		Name:         CmdBoardCardMove,
		Subcommand:   []string{"board", "card", "move"},
		Family:       feishu.FamilyBitable,
		Mutating:     true,
		AllowedModes: bothModes,
		AllowedFlags: flagSet("--app-token", "--table-id", "--record-id", "--column", "--sort-key"),
	},
}

var allowlistByName map[string]AllowedCommand

func init() {
	allowlistByName = make(map[string]AllowedCommand, len(allowlist))
	for _, cmd := range allowlist {
		allowlistByName[cmd.Name] = cmd
	}
}

func flagSet(flags ...string) map[string]bool {
	m := make(map[string]bool, len(flags))
	for _, f := range flags {
		m[f] = true
	}
	return m
}

// AllowedCommands returns a copy of all allowlisted commands.
func AllowedCommands() []AllowedCommand {
	out := make([]AllowedCommand, len(allowlist))
	for i, c := range allowlist {
		cp := c
		cp.Subcommand = append([]string(nil), c.Subcommand...)
		cp.AllowedModes = append([]IdentityMode(nil), c.AllowedModes...)
		cp.AllowedFlags = make(map[string]bool, len(c.AllowedFlags))
		for k, v := range c.AllowedFlags {
			cp.AllowedFlags[k] = v
		}
		if len(c.JSONFlags) > 0 {
			cp.JSONFlags = make(map[string]bool, len(c.JSONFlags))
			for k, v := range c.JSONFlags {
				cp.JSONFlags[k] = v
			}
		}
		out[i] = cp
	}
	return out
}

// LookupAllowedCommand looks up an allowlisted command by its dotted Name (e.g. "base.record.create").
func LookupAllowedCommand(name string) (AllowedCommand, bool) {
	cmd, ok := allowlistByName[name]
	return cmd, ok
}

// MatchSubcommand matches the leading non-flag tokens of args against the hard-coded allowlist.
// Returns the matching AllowedCommand and the remaining flag/argument tail.
func MatchSubcommand(args []string) (AllowedCommand, []string, error) {
	if len(args) == 0 {
		return AllowedCommand{}, nil, newError(
			connect.CodeInvalidArgument, "", ErrCommandNotAllowed, "", "empty lark-cli command", nil)
	}
	// Reject shell metacharacters or control bytes in every leading subcommand token immediately.
	subEnd := 0
	for subEnd < len(args) && !strings.HasPrefix(args[subEnd], "-") {
		tok := args[subEnd]
		if err := checkSafeIdentifier("subcommand", tok); err != nil {
			return AllowedCommand{}, nil, err
		}
		subEnd++
	}
	if subEnd == 0 {
		return AllowedCommand{}, nil, newError(
			connect.CodeInvalidArgument, "", ErrCommandNotAllowed, "", "missing lark-cli subcommand", nil)
	}
	sub := args[:subEnd]
	for _, cmd := range allowlist {
		if len(cmd.Subcommand) == len(sub) && slices.Equal(cmd.Subcommand, sub) {
			return cmd, args[subEnd:], nil
		}
	}
	return AllowedCommand{}, nil, newError(
		connect.CodePermissionDenied, "", ErrCommandNotAllowed, strings.Join(sub, "."),
		fmt.Sprintf("subcommand %q is not in the lark-cli allowlist", strings.Join(sub, " ")), nil)
}

// ValidateArgs checks that every flag and value in tail is permitted for cmd, carries no forbidden
// credential flags, and contains no shell metacharacters or NUL/newline injection.
func ValidateArgs(cmd AllowedCommand, tail []string) error {
	for i := 0; i < len(tail); i++ {
		tok := tail[i]
		if tok == "" {
			return newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, cmd.Name,
				"empty argument token", nil)
		}
		if strings.ContainsRune(tok, 0) {
			return newError(connect.CodeInvalidArgument, "", ErrShellMetacharacter, cmd.Name,
				"NUL byte not permitted in lark-cli argument", nil)
		}
		if !strings.HasPrefix(tok, "-") {
			// Positional arguments after flags are rejected; all allowlisted commands use named flags.
			return newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, cmd.Name,
				fmt.Sprintf("unexpected positional argument %q", tok), nil)
		}

		// Split `--flag=value` if inline syntax was used.
		flagName := tok
		hasInlineVal := false
		var val string
		if eq := strings.IndexByte(tok, '='); eq >= 0 {
			flagName = tok[:eq]
			val = tok[eq+1:]
			hasInlineVal = true
		}

		if err := checkSafeFlagName(cmd.Name, flagName); err != nil {
			return err
		}
		lowFlag := strings.ToLower(flagName)
		if forbiddenCredentialFlags[lowFlag] {
			return newError(connect.CodePermissionDenied, "", ErrForbiddenFlag, cmd.Name,
				fmt.Sprintf("flag %q is forbidden; tokens must only be passed via environment", flagName), nil)
		}
		// Reject wrapper-managed flags supplied by callers so callers cannot spoof --as or --brand.
		switch lowFlag {
		case "--as", "--brand", "--format", "--idempotency-key":
			return newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, cmd.Name,
				fmt.Sprintf("flag %q is managed by larkcli.Client and cannot be passed directly", flagName), nil)
		}
		if !cmd.AllowedFlags[flagName] {
			return newError(connect.CodePermissionDenied, "", ErrCommandNotAllowed, cmd.Name,
				fmt.Sprintf("flag %q is not allowlisted for %s", flagName, cmd.Name), nil)
		}

		if !hasInlineVal {
			if i+1 >= len(tail) {
				return newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, cmd.Name,
					fmt.Sprintf("flag %q requires a value", flagName), nil)
			}
			i++
			val = tail[i]
		}

		if cmd.JSONFlags[flagName] {
			if strings.ContainsRune(val, 0) {
				return newError(connect.CodeInvalidArgument, "", ErrShellMetacharacter, cmd.Name,
					fmt.Sprintf("NUL byte not permitted in %s", flagName), nil)
			}
		} else {
			if err := checkSafeIdentifier(flagName, val); err != nil {
				return err
			}
		}
	}
	return nil
}

// shellMetaChars lists characters forbidden in subcommands, flag names, and identifier arguments.
const shellMetaChars = ";|&`$()<>\\*?!{}[]'\""

func checkSafeFlagName(cmdName, flag string) error {
	if !strings.HasPrefix(flag, "--") || len(flag) < 3 {
		return newError(connect.CodeInvalidArgument, "", ErrShellMetacharacter, cmdName,
			fmt.Sprintf("flag %q must be a long flag (--name)", flag), nil)
	}
	for _, r := range flag[2:] {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return newError(connect.CodeInvalidArgument, "", ErrShellMetacharacter, cmdName,
			fmt.Sprintf("disallowed character in flag name %q", flag), nil)
	}
	return nil
}

func checkSafeIdentifier(field, val string) error {
	if val == "" {
		return newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, "",
			fmt.Sprintf("%s must not be empty", field), nil)
	}
	for _, r := range val {
		if r == 0 || r == '\n' || r == '\r' || r < 0x20 || r == 0x7f {
			return newError(connect.CodeInvalidArgument, "", ErrShellMetacharacter, "",
				fmt.Sprintf("control character not permitted in %s", field), nil)
		}
		if strings.ContainsRune(shellMetaChars, r) {
			return newError(connect.CodeInvalidArgument, "", ErrShellMetacharacter, "",
				fmt.Sprintf("shell metacharacter not permitted in %s", field), nil)
		}
	}
	return nil
}
