package cleanup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// RefusalError explains exactly which hard-coded deny rule blocked deletion.
type RefusalError struct {
	Path     string
	Resolved string
	Rule     string
	Reason   string
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("cleanup: refused delete of %q (resolved %q) by rule %s: %s",
		e.Path, e.Resolved, e.Rule, e.Reason)
}

func (e *RefusalError) Unwrap() error { return ErrDenied }

// compiledHubDenyDirs are the non-configurable, compiled-in protected subtrees under HubRoot
// (Master Plan 12.7 items 1–12, C21 items 12–18, Dev Plan §0.2 items 12 & 24, §5.3).
// No policy file or admin setting may remove or weaken any entry in this list.
var compiledHubDenyDirs = []struct {
	rel  string
	rule string
}{
	{rel: "db", rule: "deny_db"},
	{rel: "audit", rule: "deny_audit"},
	{rel: "archive", rule: "deny_archive_forever"},
	{rel: "secrets/archive", rule: "deny_secrets_archive"},
	{rel: "secrets/backup", rule: "deny_secrets_backup"},
	{rel: "secrets/nodes-ca", rule: "deny_secrets_nodes_ca"},
	{rel: "secrets/nodes", rule: "deny_secrets_nodes"},
	{rel: "secrets", rule: "deny_secrets"},
	{rel: "config", rule: "deny_config"},
	{rel: "providers", rule: "deny_providers"},
	{rel: "repos/_devinfo", rule: "deny_devinfo_mirror"},
	{rel: "repos", rule: "deny_repos"},
	{rel: "devinfo", rule: "deny_devinfo_cache"},
	{rel: "caches/devinfo", rule: "deny_devinfo_cache"},
	{rel: "caches/guild-devinfo", rule: "deny_devinfo_cache"},
	{rel: "run/signer", rule: "deny_signer_records"},
	{rel: "run/mnt", rule: "deny_mounted_backup_targets"},
	{rel: "mnt", rule: "deny_mounted_backup_targets"},
	{rel: "vms", rule: "deny_windows_vm"},
	{rel: "toolchains", rule: "deny_toolchains"},
	{rel: "bin", rule: "deny_binaries"},
	{rel: "bin.prev", rule: "deny_binaries_prev"},
	{rel: "backups", rule: "deny_backups"},
	{rel: "hermes/memories", rule: "deny_hermes_memories"},
	{rel: "hermes/skills", rule: "deny_hermes_skills"},
	{rel: "hermes/config", rule: "deny_hermes_config"},
}

// compiledSystemDenyPrefixes are absolute host paths that Guild Hall clean-up may NEVER delete
// regardless of ExtraAllowedCacheRoots (Master Plan R2, R4, C21 item 15, WP-123).
var compiledSystemDenyRoots = []struct {
	abs  string
	rule string
	why  string
}{
	{abs: "/opt/guildhall", rule: "deny_opt_guildhall", why: "/opt/guildhall is root-owned signer infrastructure"},
}

// protectedFileSuffixes are credential/keychain/VM artifacts that must never be deleted (Master Plan 12.7 items 4 & 9).
var protectedFileSuffixes = []string{
	".keychain",
	".keychain-db",
	".p8",
	".p12",
	".mobileprovision",
	".vmwarevm",
	".utm",
}

// DeleterOptions configures the guarded Deleter.
type DeleterOptions struct {
	// HubRoot is the hub data directory ($GH, e.g. /Users/guildhall/GuildHall). Required.
	HubRoot string
	// ExtraAllowedCacheRoots are optional cache directories outside HubRoot permitted by
	// Master Plan 12.7 item 11 (e.g. DerivedData, CoreSimulator, .gradle, package caches).
	// Never include keychains, home roots, /opt/guildhall, signer RAM disks, or system directories here.
	ExtraAllowedCacheRoots []string
	// SignerMountPrefixes optionally specifies additional mounted signer RAM disk prefixes
	// beyond the built-in `/Volumes/guildsign-` and `/Volumes/guild-sign-` prefixes (useful for
	// custom signer configs and fortress tests).
	SignerMountPrefixes []string
	// DevinfoCachePaths optionally specifies additional devinfo checkout cache paths outside
	// HubRoot that are unconditionally denied.
	DevinfoCachePaths []string
	ActiveSet         ActiveSetProvider
	WorktreeGuard     WorktreeGuard
	BranchLockChecker BranchLockChecker
	BackupGuard       BackupGuard
	Audit             AuditSink
	Metrics           Metrics
	Logger            *slog.Logger
}

// Deleter is the sole recursive file remover in guildd. Every Delete call resolves symlinks,
// enforces allowed roots, and checks the compiled deny list before calling os.RemoveAll.
type Deleter struct {
	hubRoot             string // canonical absolute path (symlinks resolved)
	allowedRoots        []string
	denyRoots           []denyEntry
	systemDenyRoots     []denyEntry
	signerMountPrefixes []string
	activeSet           ActiveSetProvider
	wtGuard             WorktreeGuard
	branchLocks         BranchLockChecker
	backupGuard         BackupGuard
	audit               AuditSink
	metrics             Metrics
	log                 *slog.Logger
}

type denyEntry struct {
	abs  string
	rule string
	why  string
}

// NewDeleter constructs a guarded Deleter rooted at opts.HubRoot.
func NewDeleter(opts DeleterOptions) (*Deleter, error) {
	if opts.HubRoot == "" {
		return nil, errors.New("cleanup: HubRoot is required")
	}
	hubRoot, err := canonicalPath(opts.HubRoot)
	if err != nil {
		return nil, fmt.Errorf("cleanup: canonicalize HubRoot %q: %w", opts.HubRoot, err)
	}

	// Build hard-coded system deny roots (canonicalized for macOS symlinks too).
	sysDeny := make([]denyEntry, 0, len(compiledSystemDenyRoots)*2+len(opts.DevinfoCachePaths))
	for _, s := range compiledSystemDenyRoots {
		sysDeny = append(sysDeny, denyEntry{abs: filepath.Clean(s.abs), rule: s.rule, why: s.why})
		if cs, cerr := canonicalPath(s.abs); cerr == nil && cs != filepath.Clean(s.abs) {
			sysDeny = append(sysDeny, denyEntry{abs: cs, rule: s.rule, why: s.why})
		}
	}
	for _, dp := range opts.DevinfoCachePaths {
		if strings.TrimSpace(dp) == "" {
			continue
		}
		if cdp, cerr := canonicalPath(dp); cerr == nil {
			sysDeny = append(sysDeny, denyEntry{
				abs:  cdp,
				rule: "deny_devinfo_cache",
				why:  "guild-devinfo checkout cache is on the hard-coded deny list",
			})
		}
	}

	// Build signer RAM disk mount prefixes (built-in + configured).
	signerPrefixes := []string{
		"/volumes/guildsign-",
		"/volumes/guild-sign-",
		"/private/volumes/guildsign-",
		"/private/volumes/guild-sign-",
	}
	for _, sp := range opts.SignerMountPrefixes {
		sp = strings.TrimSpace(sp)
		if sp == "" {
			continue
		}
		signerPrefixes = append(signerPrefixes, strings.ToLower(filepath.ToSlash(filepath.Clean(sp))))
		if csp, cerr := canonicalPath(sp); cerr == nil {
			lower := strings.ToLower(filepath.ToSlash(csp))
			// Preserve trailing dash if caller supplied a prefix ending with "-"
			if strings.HasSuffix(sp, "-") && !strings.HasSuffix(lower, "-") {
				lower += "-"
			}
			signerPrefixes = append(signerPrefixes, lower)
		}
	}

	allowed := []string{hubRoot}
	for _, r := range opts.ExtraAllowedCacheRoots {
		if strings.TrimSpace(r) == "" {
			continue
		}
		cr, err := canonicalPath(r)
		if err != nil {
			return nil, fmt.Errorf("cleanup: canonicalize cache root %q: %w", r, err)
		}
		// Never allow a cache root that is a parent of HubRoot, filesystem root, /opt/guildhall,
		// or a mounted signer RAM disk.
		if cr == string(filepath.Separator) || isSameOrUnder(hubRoot, cr) {
			return nil, fmt.Errorf("cleanup: unsafe extra cache root %q (resolved %q)", r, cr)
		}
		for _, sd := range sysDeny {
			if isSameOrUnder(cr, sd.abs) || isUnder(sd.abs, cr) {
				return nil, fmt.Errorf("cleanup: extra cache root %q overlaps protected system path %q", r, sd.abs)
			}
		}
		if matchesSignerMountPrefix(cr, signerPrefixes) {
			return nil, fmt.Errorf("cleanup: extra cache root %q overlaps signing RAM disk prefix", r)
		}
		allowed = append(allowed, cr)
	}

	deny := make([]denyEntry, 0, len(compiledHubDenyDirs))
	for _, item := range compiledHubDenyDirs {
		deny = append(deny, denyEntry{
			abs:  filepath.Join(hubRoot, filepath.FromSlash(item.rel)),
			rule: item.rule,
			why:  "path is inside compiled deny list",
		})
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	wtGuard := opts.WorktreeGuard
	if wtGuard == nil {
		wtGuard = GitWorktreeGuard{}
	}
	return &Deleter{
		hubRoot:             hubRoot,
		allowedRoots:        allowed,
		denyRoots:           deny,
		systemDenyRoots:     sysDeny,
		signerMountPrefixes: signerPrefixes,
		activeSet:           opts.ActiveSet,
		wtGuard:             wtGuard,
		branchLocks:         opts.BranchLockChecker,
		backupGuard:         opts.BackupGuard,
		audit:               opts.Audit,
		metrics:             opts.Metrics,
		log:                 logger,
	}, nil
}

// HubRoot returns the canonical hub root path.
func (d *Deleter) HubRoot() string { return d.hubRoot }

// DenyPaths returns the absolute compiled deny-list paths under HubRoot (useful for verification and tests).
func (d *Deleter) DenyPaths() []string {
	out := make([]string, 0, len(d.denyRoots))
	for _, e := range d.denyRoots {
		out = append(out, e.abs)
	}
	return out
}

// Check validates whether path is permitted for deletion without removing anything.
// It validates both the entry's own canonical location (parent symlinks resolved) and its full
// symlink-resolved target, returning the canonical path to remove or *RefusalError (wrapping ErrDenied).
func (d *Deleter) Check(ctx context.Context, path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", &RefusalError{Path: path, Rule: "deny_empty", Reason: "empty path"}
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		return "", &RefusalError{Path: path, Rule: "deny_resolve_error", Reason: err.Error()}
	}
	abs = filepath.Clean(abs)

	// Check the entry's own location (resolving symlinks in parent directories only) so a symlink
	// living inside a denied directory (e.g. archive/link -> tmp/ok) is also refused.
	parentCanon, err := canonicalPath(filepath.Dir(abs))
	if err != nil {
		return "", &RefusalError{Path: path, Rule: "deny_resolve_error", Reason: err.Error()}
	}
	ownPath := filepath.Join(parentCanon, filepath.Base(abs))
	if ref := d.checkSinglePath(ctx, path, ownPath); ref != nil {
		return "", ref
	}

	// Now follow symlinks on the target itself (including dangling symlinks) so a symlink inside
	// tmp/ pointing into archive/, secrets/, /opt/guildhall, signer RAM disk, or outside allowed roots
	// is refused.
	resolved, err := resolveForDelete(abs)
	if err != nil {
		return "", &RefusalError{Path: path, Rule: "deny_resolve_error", Reason: err.Error()}
	}
	if resolved != ownPath {
		if ref := d.checkSinglePath(ctx, path, resolved); ref != nil {
			return "", ref
		}
	}

	// If ownPath is an existing directory (not a symlink), walk its subtree to guarantee no
	// descendant inside it is denied, active, locked, or a dirty worktree.
	if info, err := os.Lstat(ownPath); err == nil && info.IsDir() {
		if ref := d.checkSubtree(ctx, path, ownPath); ref != nil {
			return "", ref
		}
	}

	return ownPath, nil
}

func (d *Deleter) checkSinglePath(ctx context.Context, orig, resolved string) *RefusalError {
	// 1. Refuse signing RAM disks anywhere (Master Plan C21 item 15, R4, WP-123).
	if matchesSignerMountPrefix(resolved, d.signerMountPrefixes) {
		return &RefusalError{
			Path:     orig,
			Resolved: resolved,
			Rule:     "deny_signing_ramdisk",
			Reason:   "signing RAM disk is owned by guild-signer",
		}
	}

	// 2. Refuse hard-coded system deny roots (/opt/guildhall/, external devinfo caches) BEFORE allowed-roots check.
	for _, sd := range d.systemDenyRoots {
		if isSameOrUnder(resolved, sd.abs) || isUnder(sd.abs, resolved) {
			return &RefusalError{
				Path:     orig,
				Resolved: resolved,
				Rule:     sd.rule,
				Reason:   sd.why,
			}
		}
	}

	// 3. Refuse anything outside the allowed roots, AND refuse deleting an allowed root itself.
	inAllowed := false
	for _, root := range d.allowedRoots {
		if resolved == root {
			return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_root_itself", Reason: "cannot delete allowed root directory"}
		}
		if isUnder(resolved, root) {
			inAllowed = true
			break
		}
	}
	if !inAllowed {
		return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_outside_allowed_roots", Reason: "path resolves outside allowed clean-up roots"}
	}

	// 4. Refuse devinfo checkout caches anywhere by path segment (_devinfo, guild-devinfo).
	if isDevinfoProtectedPath(resolved) {
		return &RefusalError{
			Path:     orig,
			Resolved: resolved,
			Rule:     "deny_devinfo_cache",
			Reason:   "guild-devinfo checkout cache is never deleted by clean-up",
		}
	}

	// 5. Refuse protected file/bundle suffixes (keychains, keys, provisioning profiles, VM bundles).
	base := filepath.Base(resolved)
	lowerBase := strings.ToLower(base)
	for _, suf := range protectedFileSuffixes {
		if strings.HasSuffix(lowerBase, suf) {
			return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_protected_artifact", Reason: "protected credential, keychain, or VM artifact (" + suf + ")"}
		}
	}

	// 6. Refuse Hermes memories/skills and hidden .hermes* memory/skill/config paths anywhere under HubRoot.
	if isHermesProtectedPath(resolved) {
		return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_hermes_state", Reason: "Hermes memories, skills, and configuration are never deleted"}
	}

	// 7. Refuse every compiled deny-list root AND any ancestor of a deny-list root.
	for _, entry := range d.denyRoots {
		if entry.rule == "deny_backups" && d.isAllowedBackupScratch(ctx, resolved) {
			continue
		}
		if isSameOrUnder(resolved, entry.abs) {
			return &RefusalError{Path: orig, Resolved: resolved, Rule: entry.rule, Reason: entry.why}
		}
		if isUnder(entry.abs, resolved) {
			return &RefusalError{Path: orig, Resolved: resolved, Rule: entry.rule, Reason: "path is an ancestor of compiled deny-list path"}
		}
	}

	// 8. Refuse active set (running turn worktree, running build job workspace; Master Plan 12.7 item 8).
	if d.activeSet != nil {
		for _, ap := range d.activeSet.ActivePaths() {
			capPath, err := canonicalPath(ap)
			if err != nil {
				continue
			}
			if isSameOrUnder(resolved, capPath) || isUnder(capPath, resolved) {
				return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_active_set", Reason: "path belongs to an active turn or running build job"}
			}
		}
	}

	// 9. Refuse dirty, stashed, unpushed, or branch-locked worktrees and private thread scratch folders
	// (Master Plan 12.5, 12.7 item 6, WP-123).
	for _, container := range []struct {
		dir  string
		rule string
	}{
		{dir: filepath.Join(d.hubRoot, "worktrees"), rule: "deny_worktrees_root"},
		{dir: filepath.Join(d.hubRoot, "scratch"), rule: "deny_scratch_root"},
	} {
		if resolved == container.dir {
			return &RefusalError{Path: orig, Resolved: resolved, Rule: container.rule, Reason: "cannot delete worktree container directory"}
		}
		if isUnder(resolved, container.dir) {
			wtDir := firstChildUnder(resolved, container.dir)
			if d.branchLocks != nil {
				locked, why, lerr := d.branchLocks.HasActiveBranchLock(ctx, wtDir)
				if lerr != nil {
					return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_branch_lock_check_failed", Reason: lerr.Error()}
				}
				if locked {
					if why == "" {
						why = "worktree holds an active branch lock"
					}
					return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_branch_lock_held", Reason: why}
				}
			}
			if d.wtGuard != nil {
				clean, why, err := d.wtGuard.IsCleanAndPushed(ctx, wtDir)
				if err != nil {
					return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_worktree_check_failed", Reason: err.Error()}
				}
				if !clean {
					return &RefusalError{Path: orig, Resolved: resolved, Rule: "deny_dirty_worktree", Reason: why}
				}
			}
		}
	}

	return nil
}

// isAllowedBackupScratch implements Dev Plan §5.3 and Master Plan C22: only scratch subdirectories
// under $GH/backups/drills/scratch-* and $GH/backups/restore-test/<job_id> are deletable, never
// drill reports within retention and never backup sets protected by BackupGuard.
func (d *Deleter) isAllowedBackupScratch(ctx context.Context, resolved string) bool {
	drillsDir := filepath.Join(d.hubRoot, "backups", "drills")
	if isUnder(resolved, drillsDir) {
		rel, err := filepath.Rel(drillsDir, resolved)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return false
		}
		top := strings.Split(filepath.ToSlash(rel), "/")[0]
		if !strings.HasPrefix(top, "scratch-") {
			return false
		}
		if d.backupGuard != nil {
			if protected, _ := d.backupGuard.IsProtectedBackup(ctx, resolved); protected {
				return false
			}
		}
		return true
	}

	restoreTestDir := filepath.Join(d.hubRoot, "backups", "restore-test")
	if isUnder(resolved, restoreTestDir) {
		rel, err := filepath.Rel(restoreTestDir, resolved)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return false
		}
		if d.backupGuard != nil {
			if protected, _ := d.backupGuard.IsProtectedBackup(ctx, resolved); protected {
				return false
			}
		}
		return true
	}

	return false
}

func (d *Deleter) checkSubtree(ctx context.Context, orig, rootDir string) *RefusalError {
	var refusal *RefusalError
	_ = filepath.WalkDir(rootDir, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || p == rootDir {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			// Check where a symlink inside the directory points; refuse link-poisoned subtrees
			// and fail closed if symlink resolution fails.
			target, rerr := resolveForDelete(p)
			if rerr != nil {
				refusal = &RefusalError{Path: p, Rule: "deny_resolve_error", Reason: rerr.Error()}
				return filepath.SkipAll
			}
			if ref := d.checkSinglePath(ctx, p, target); ref != nil {
				refusal = ref
				return filepath.SkipAll
			}
			return nil
		}
		if ref := d.checkSinglePath(ctx, orig, p); ref != nil {
			refusal = ref
			return filepath.SkipAll
		}
		return nil
	})
	return refusal
}

// Delete is the ONLY function in guildd permitted to call os.RemoveAll (Dev Plan §5.3, .golangci.yml).
// Every refusal is logged at error level, counted in metrics, and audited as cleanup.refused.
func (d *Deleter) Delete(ctx context.Context, path string) error {
	resolved, err := d.Check(ctx, path)
	if err != nil {
		d.recordRefusal(ctx, path, err)
		return err
	}
	if err := os.RemoveAll(resolved); err != nil {
		return fmt.Errorf("cleanup: remove %q: %w", resolved, err)
	}
	return nil
}

func (d *Deleter) recordRefusal(ctx context.Context, path string, err error) {
	rule := "deny_unknown"
	resolved := ""
	reason := err.Error()
	var ref *RefusalError
	if errors.As(err, &ref) {
		rule = ref.Rule
		resolved = ref.Resolved
		reason = ref.Reason
	}
	d.log.Error("cleanup refused delete", "path", path, "resolved", resolved, "rule", rule, "reason", reason)
	if d.metrics != nil {
		d.metrics.IncRefusal(rule)
	}
	if d.audit != nil {
		if aerr := d.audit.Record(ctx, AuditEvent{
			Action: AuditActionRefused,
			Actor:  "system",
			Target: path,
			Detail: map[string]any{
				"path":     path,
				"resolved": resolved,
				"rule":     rule,
				"reason":   reason,
			},
		}); aerr != nil {
			d.log.Error("cleanup: audit cleanup.refused failed", "err", aerr)
		}
	}
}

func matchesSignerMountPrefix(resolved string, prefixes []string) bool {
	lower := strings.ToLower(filepath.ToSlash(filepath.Clean(resolved)))
	for _, pref := range prefixes {
		if pref == "" {
			continue
		}
		if strings.HasPrefix(lower, pref) {
			return true
		}
		// Also block deleting an ancestor directory of a configured signer mount prefix (e.g. a
		// custom mount base dir) when the prefix ends with a mount-name stem.
		prefDir := strings.TrimSuffix(filepath.ToSlash(filepath.Dir(pref)), "/")
		if prefDir != "" && prefDir != "/" && prefDir != "/volumes" && prefDir != "/private/volumes" && lower == prefDir {
			return true
		}
	}
	return false
}

func isDevinfoProtectedPath(p string) bool {
	parts := strings.Split(filepath.ToSlash(p), "/")
	for _, seg := range parts {
		lower := strings.ToLower(seg)
		if lower == "_devinfo" || lower == "guild-devinfo" {
			return true
		}
	}
	return false
}

func isHermesProtectedPath(p string) bool {
	parts := strings.Split(filepath.ToSlash(p), "/")
	for i, seg := range parts {
		lower := strings.ToLower(seg)
		if strings.HasPrefix(lower, ".hermes") {
			// Protect .hermes*/memories, .hermes*/skills, and .hermes*/config*
			if i+1 < len(parts) {
				next := strings.ToLower(parts[i+1])
				if next == "memories" || next == "skills" || strings.HasPrefix(next, "config") {
					return true
				}
			}
			// Also refuse deleting the .hermes* directory itself since it contains memories & skills.
			if i == len(parts)-1 {
				return true
			}
		}
	}
	return false
}

// resolveForDelete resolves path to a canonical absolute path, following symlinks (including
// dangling symlinks) so a symlink pointing into a protected directory or outside allowed roots
// is caught before deletion.
func resolveForDelete(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("abs %q: %w", path, err)
	}
	abs = filepath.Clean(abs)

	// If the final element is a symlink, handle both valid and dangling targets explicitly.
	if info, lerr := os.Lstat(abs); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		if eval, eerr := filepath.EvalSymlinks(abs); eerr == nil {
			return filepath.Clean(eval), nil
		}
		// Dangling symlink: resolve the link target relative to its parent directory.
		target, rerr := os.Readlink(abs)
		if rerr != nil {
			return "", fmt.Errorf("readlink %q: %w", abs, rerr)
		}
		if !filepath.IsAbs(target) {
			parent, perr := canonicalPath(filepath.Dir(abs))
			if perr != nil {
				parent = filepath.Dir(abs)
			}
			target = filepath.Join(parent, target)
		}
		return canonicalPath(target)
	}
	return canonicalPath(abs)
}

// canonicalPath resolves symlinks on the longest existing prefix of path, then joins the
// remaining cleaned path elements.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(eval), nil
	}
	// Walk upward until an existing ancestor is found, resolve symlinks on it, then re-attach tail.
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{filepath.Clean(eval)}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

func isSameOrUnder(path, root string) bool {
	if path == root {
		return true
	}
	return isUnder(path, root)
}

func isUnder(path, root string) bool {
	if root == string(filepath.Separator) {
		return path != root && strings.HasPrefix(path, root)
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

func firstChildUnder(path, root string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return path
	}
	top := strings.Split(filepath.ToSlash(rel), "/")[0]
	return filepath.Join(root, top)
}
