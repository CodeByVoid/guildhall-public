package alerts_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

var (
	// Matches SQL write statements targeting table `alert` (not alert_state, alert_delivery, etc.).
	reSQLAlertWrite = regexp.MustCompile(`(?is)\b(?:INSERT(?:\s+OR\s+\w+)?\s+INTO|UPDATE|DELETE\s+FROM)\s+["'` + "`" + `]?alert\b`)

	// Suspicious admin-broadcast / alert target tokens inside a Feishu send call.
	reAlertOrAdminBroadcast = regexp.MustCompile(`(?i)\b(?:alerts\.feishu_group|admins_group|admin_group|all_admins|alert_admins)\b`)
)

// Packages explicitly allowed to send non-alert Feishu messages/cards (single-user invites,
// ownership transfers, on-duty handoff notices, two-person confirmations, reports, approvals, MCP).
var allowedNonAlertFeishuPackages = map[string]bool{
	"internal/feishu":    true,
	"internal/alerts":    true,
	"internal/onduty":    true,
	"internal/members":   true,
	"internal/twoperson": true,
	"internal/reports":   true,
	"internal/relay":     true,
	"internal/identity":  true,
	"internal/mcp":       true,
}

var feishuSendFuncNames = map[string]bool{
	"SendCard":             true,
	"SendTextMessage":      true,
	"SendMessage":          true,
	"SendInteractiveCard":  true,
	"PlanNoticeCardIntent": true,
	"PlanCardIntent":       true,
}

func backendRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve current test file path")
	}
	// file is <repo>/backend/internal/alerts/boundary_test.go -> go up 3 levels to <repo>/backend.
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// TestNoDirectAdminNotificationsOutsideAlerts is the WP-182 CI boundary guard test (AGENTS.md §4,
// Dev Plan §22 WP-182 step 6 & Acceptance (g), Master Plan C24).
//
// It scans EVERY non-test production Go file under backend/ verifying:
//  1. ONLY backend/internal/alerts/ writes to SQLite table `alert` (INSERT/UPDATE/DELETE).
//  2. ONLY backend/internal/alerts/ and backend/internal/feishu/ call RenderAlertCard.
//  3. NO package outside backend/internal/alerts/ (except the external dead-hub watchdog in
//     internal/hubstatus/watchdog.go & cmd/guildctl/) sends direct admin-broadcast or alert
//     Feishu notifications bypassing alerts.Raise.
func TestNoDirectAdminNotificationsOutsideAlerts(t *testing.T) {
	root := backendRoot(t)
	var (
		violations   []string
		filesScanned int
	)

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		if d.IsDir() {
			// Skip generated code, hidden dirs (not root "."), and fake test hub fixture server.
			if rel == "gen" || rel == "cmd/fakehub" || (rel != "." && strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}

		filesScanned++
		fileViolations, err := scanFileForAlertBoundaryViolations(rel, path, nil)
		if err != nil {
			return err
		}
		violations = append(violations, fileViolations...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk backend tree: %v", err)
	}
	if filesScanned < 50 {
		t.Fatalf("expected >= 50 production Go files scanned under %s, got %d", root, filesScanned)
	}

	if len(violations) > 0 {
		t.Fatalf("alert/notification boundary violations detected:\n  - %s", strings.Join(violations, "\n  - "))
	}
}

// TestBoundaryScannerDetectsViolations proves the static AST/SQL guard catches real violations
// rather than passing vacuously.
func TestBoundaryScannerDetectsViolations(t *testing.T) {
	cases := []struct {
		name    string
		relPath string
		src     string
		wantSub string
	}{
		{
			name:    "direct INSERT INTO alert outside internal/alerts",
			relPath: "internal/backup/rogue.go",
			src: `package backup
func rogue(w execer) {
	_, _ = w.Exec("INSERT INTO alert (id, kind) VALUES ('alr_1', 'backup_failed')")
}`,
			wantSub: "SQL write to table `alert`",
		},
		{
			name:    "direct UPDATE alert outside internal/alerts",
			relPath: "internal/nodes/rogue.go",
			src: `package nodes
func rogue(w execer) {
	_, _ = w.Exec("UPDATE alert SET resolved_at = 1 WHERE id = ?")
}`,
			wantSub: "SQL write to table `alert`",
		},
		{
			name:    "RenderAlertCard outside internal/alerts and internal/feishu",
			relPath: "internal/cleanup/rogue.go",
			src: `package cleanup
import "github.com/CodeByVoid/guildhall/backend/internal/feishu"
func rogue() {
	_ = feishu.RenderAlertCard("en", feishu.DeepLinkConfig{}, feishu.AlertCardData{})
}`,
			wantSub: "RenderAlertCard",
		},
		{
			name:    "direct Feishu SendCard from non-allowed package",
			relPath: "internal/backup/rogue_notify.go",
			src: `package backup
func rogue(c client) {
	_, _ = c.SendCard(nil, "chat_id", "oc_admins", nil, "uuid")
}`,
			wantSub: "direct Feishu send",
		},
		{
			name:    "admin-group alert broadcast inside allowed non-alert package",
			relPath: "internal/members/rogue_broadcast.go",
			src: `package members
func rogue(c client) {
	_, _ = c.SendCard(nil, "chat_id", "alerts.feishu_group", nil, "uuid")
}`,
			wantSub: "admin-broadcast",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs, err := scanFileForAlertBoundaryViolations(tc.relPath, tc.relPath, []byte(tc.src))
			if err != nil {
				t.Fatalf("scan %s: %v", tc.relPath, err)
			}
			if len(vs) == 0 {
				t.Fatalf("expected boundary violation containing %q, got none", tc.wantSub)
			}
			joined := strings.Join(vs, "; ")
			if !strings.Contains(joined, tc.wantSub) {
				t.Fatalf("violations %q did not contain %q", joined, tc.wantSub)
			}
		})
	}
}

func scanFileForAlertBoundaryViolations(relPath, fsPath string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	var srcArg any
	if src != nil {
		srcArg = src
	}
	file, err := parser.ParseFile(fset, fsPath, srcArg, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", relPath, err)
	}

	pkgDir := filepath.ToSlash(filepath.Dir(relPath))
	inAlerts := pkgDir == "internal/alerts" || strings.HasPrefix(pkgDir, "internal/alerts/")
	inFeishu := pkgDir == "internal/feishu" || strings.HasPrefix(pkgDir, "internal/feishu/")
	isExternalWatchdog := relPath == "internal/hubstatus/watchdog.go" ||
		pkgDir == "cmd/guildctl" || strings.HasPrefix(pkgDir, "cmd/guildctl/")

	var violations []string

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BasicLit:
			if node.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(node.Value)
			if err != nil {
				return true
			}
			// Rule 1: ONLY internal/alerts may write to SQLite table `alert`.
			if !inAlerts && reSQLAlertWrite.MatchString(val) {
				pos := fset.Position(node.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: forbidden SQL write to table `alert` outside internal/alerts", relPath, pos.Line))
			}

		case *ast.CallExpr:
			fnName := callFuncName(node.Fun)
			if fnName == "" {
				return true
			}
			// Rule 2: RenderAlertCard is restricted to internal/alerts and internal/feishu.
			if fnName == "RenderAlertCard" && !inAlerts && !inFeishu {
				pos := fset.Position(node.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: forbidden RenderAlertCard call outside internal/alerts and internal/feishu", relPath, pos.Line))
			}

			// Rule 3: No direct Feishu notification / admin-broadcast bypassing alerts.Raise.
			if feishuSendFuncNames[fnName] && !inAlerts && !inFeishu && !isExternalWatchdog {
				if !isAllowedNonAlertPackage(pkgDir) {
					pos := fset.Position(node.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: forbidden direct Feishu send %s() outside internal/alerts (use alerts.Raise)", relPath, pos.Line, fnName))
					return true
				}
				// Even inside non-alert card senders (e.g. members/onduty/reports), forbid alert or admin-broadcast arguments.
				for _, arg := range node.Args {
					if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, uerr := strconv.Unquote(lit.Value); uerr == nil {
							if s == "alert" || reAlertOrAdminBroadcast.MatchString(s) {
								pos := fset.Position(node.Pos())
								violations = append(violations, fmt.Sprintf("%s:%d: forbidden admin-broadcast/alert Feishu send %s(%q) outside internal/alerts", relPath, pos.Line, fnName, s))
							}
						}
					}
				}
			}
		}
		return true
	})

	return violations, nil
}

func callFuncName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	default:
		return ""
	}
}

func isAllowedNonAlertPackage(pkgDir string) bool {
	if allowedNonAlertFeishuPackages[pkgDir] {
		return true
	}
	for p := range allowedNonAlertFeishuPackages {
		if strings.HasPrefix(pkgDir, p+"/") {
			return true
		}
	}
	return false
}
