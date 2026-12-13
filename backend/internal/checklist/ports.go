package checklist

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/devaccounts"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ---------- Inspector ports ----------

// DevinfoInspector reads non-secret state from the guild-devinfo repository for checklist auto-detectors.
type DevinfoInspector interface {
	ReadAppRegistry(ctx context.Context, appKey string) (reg *devinfo.AppRegistry, commitSHA string, found bool, err error)
	IsAppAtPin(ctx context.Context, appKey string) (commitSHA string, found bool, err error)
	HasMatchProfiles(ctx context.Context, teamID string, bundleIDs []string) (found bool, detail string, err error)
	HasAndroidKeystore(ctx context.Context, appKey string, reg *devinfo.AppRegistry) (found bool, detail string, err error)
	HasRecipient(ctx context.Context, memberID, githubLogin string) (entry devinfo.RecipientEntry, found bool, err error)
	HasReencryptCommit(ctx context.Context, recipientName, ageKey string, added bool) (commitSHA string, found bool, err error)
	VerifyDevinfo(ctx context.Context) (devinfo.VerifyReport, error)
	VerifyAppRepo(ctx context.Context, appKey string) (devinfo.VerifyReport, error)
	ListRotationSecrets(ctx context.Context, runStartedAtMs int64, windowsProvider string) ([]RotationItem, error)
}

// AppRepoInspector inspects an app repository's default branch for `guild.yaml` with `devinfo.app`.
type AppRepoInspector interface {
	HasGuildYAML(ctx context.Context, appKey string) (commitOrPath string, found bool, err error)
}

// PackageJobInspector checks whether a `package` build job for appKey reached `Succeeded`.
type PackageJobInspector interface {
	HasSucceededPackageJob(ctx context.Context, appKey string) (jobID string, found bool, err error)
}

// DevAccountInspector checks developer account confirmation, Apple checked bundle IDs, and
// whether a member holds Apple Account Holder / Google Play owner roles.
type DevAccountInspector interface {
	IsPlatformConfirmed(ctx context.Context, platform, accountKey string) (bool, error)
	ListCheckedBundleIDs(ctx context.Context, teamID string) ([]string, error)
	IsAccountHolderOrOwner(ctx context.Context, memberID, name, email string) (bool, []string, error)
	IsTeamMirrorEnabled(ctx context.Context) (bool, devaccounts.TeamMirror, error)
}

// GitHubTeamMembershipChecker checks whether a GitHub login is currently in the mirrored team.
type GitHubTeamMembershipChecker interface {
	IsMemberInTeam(ctx context.Context, org, team, login string) (bool, error)
}

// RevokeRMInput specifies revoking `release_manager` for a member during `remove_release_manager`.
type RevokeRMInput struct {
	ActorID    string
	MemberID   string
	Reason     string
	ClientKind identity.ClientKind
}

// RoleManager checks and revokes `release_manager` grants without querying `role_grant` directly
// (AGENTS.md §4 package boundary).
type RoleManager interface {
	HasReleaseManagerGrant(ctx context.Context, memberID string) (bool, error)
	RevokeReleaseManager(ctx context.Context, in RevokeRMInput) (*identity.TwoPersonPending, error)
}

// HandoverLink identifies an open WP-183 handover and its `devinfo_recipient` item.
type HandoverLink struct {
	HandoverID string
	ItemID     string
	ItemState  string // "todo" | "reassigned" | "closed" | "waived"
}

// HandoverPort links to and resolves the WP-183 `devinfo_recipient` handover item during
// `remove_release_manager` (Master Plan 22.18, WP-194).
type HandoverPort interface {
	FindOrStartDevinfoItem(ctx context.Context, actorID, memberID string) (*HandoverLink, error)
	ResolveDevinfoItem(ctx context.Context, actorID string, clientKind identity.ClientKind, itemID, note string) error
}

// AuditEvent is one non-secret audit record emitted by internal/checklist.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records checklist audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink writes audit rows atomically inside a store.Writer transaction.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// NewAuditSink adapts *audit.Log onto TxAuditSink.
func NewAuditSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogSink{log: log}
}

type auditLogSink struct {
	log *audit.Log
}

func (a auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

func (a auditLogSink) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// TokenVerifier verifies Bearer tokens when SigningHandler runs without api auth middleware.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// ScheduleRegistrar matches *scheduler.Scheduler.RegisterHandler.
type ScheduleRegistrar interface {
	RegisterHandler(name string, h scheduler.Handler) error
}

// ---------- Standard production adapters ----------

// NewDevaccountsInspector adapts *devaccounts.Service onto DevAccountInspector.
func NewDevaccountsInspector(svc *devaccounts.Service) DevAccountInspector {
	if svc == nil {
		return nil
	}
	return devaccountsInspectorAdapter{svc: svc}
}

type devaccountsInspectorAdapter struct {
	svc *devaccounts.Service
}

func (a devaccountsInspectorAdapter) IsPlatformConfirmed(ctx context.Context, platform, accountKey string) (bool, error) {
	st, err := a.svc.CheckDeveloperAccount(ctx, platform, accountKey)
	if err != nil {
		return false, err
	}
	return st.IsConfirmed(), nil
}

func (a devaccountsInspectorAdapter) ListCheckedBundleIDs(ctx context.Context, teamID string) ([]string, error) {
	return a.svc.ListCheckedBundleIDs(ctx, teamID)
}

func (a devaccountsInspectorAdapter) IsAccountHolderOrOwner(ctx context.Context, memberID, name, email string) (bool, []string, error) {
	return a.svc.IsAccountHolderOrOwner(ctx, memberID, name, email)
}

func (a devaccountsInspectorAdapter) IsTeamMirrorEnabled(ctx context.Context) (bool, devaccounts.TeamMirror, error) {
	return a.svc.IsTeamMirrorEnabled(ctx)
}

// NewGitHubTeamMembershipAdapter adapts devaccounts.GitHubTeamReader onto GitHubTeamMembershipChecker.
func NewGitHubTeamMembershipAdapter(r devaccounts.GitHubTeamReader) GitHubTeamMembershipChecker {
	if r == nil {
		return nil
	}
	return ghTeamMembershipAdapter{r: r}
}

type ghTeamMembershipAdapter struct {
	r devaccounts.GitHubTeamReader
}

func (a ghTeamMembershipAdapter) IsMemberInTeam(ctx context.Context, org, team, login string) (bool, error) {
	logins, err := a.r.ListTeamMembers(ctx, org, team)
	if err != nil {
		return false, err
	}
	want := strings.ToLower(strings.TrimSpace(login))
	for _, l := range logins {
		if strings.ToLower(strings.TrimSpace(l)) == want {
			return true, nil
		}
	}
	return false, nil
}

// NewIdentityRoleManager adapts *identity.Service onto RoleManager so internal/checklist never
// reads `role_grant` directly and removing the last release_manager routes through real twoperson.
func NewIdentityRoleManager(idSvc *identity.Service) RoleManager {
	if idSvc == nil {
		return nil
	}
	return identityRoleManager{svc: idSvc}
}

type identityRoleManager struct {
	svc *identity.Service
}

func (m identityRoleManager) HasReleaseManagerGrant(ctx context.Context, memberID string) (bool, error) {
	grants, err := m.svc.RolesOf(ctx, memberID)
	if err != nil {
		return false, err
	}
	for _, g := range grants {
		if g.Role == identity.RoleReleaseManager {
			return true, nil
		}
	}
	return false, nil
}

func (m identityRoleManager) RevokeReleaseManager(ctx context.Context, in RevokeRMInput) (*identity.TwoPersonPending, error) {
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "remove_release_manager guided checklist"
	}
	res, err := m.svc.RevokeRoleWithResult(ctx, identity.RevokeRoleInput{
		ActorID:    in.ActorID,
		MemberID:   in.MemberID,
		Role:       identity.RoleReleaseManager,
		Scope:      identity.ScopeAll,
		Reason:     reason,
		ClientKind: in.ClientKind,
	})
	if err != nil {
		return nil, err
	}
	return res.TwoPerson, nil
}

// NewHandoverPort adapts *handover.Service + *store.Store onto HandoverPort.
func NewHandoverPort(svc *handover.Service, st *store.Store) HandoverPort {
	if st == nil && svc == nil {
		return nil
	}
	return &handoverPortAdapter{svc: svc, store: st}
}

type handoverPortAdapter struct {
	svc   *handover.Service
	store *store.Store
}

func (a *handoverPortAdapter) FindOrStartDevinfoItem(ctx context.Context, actorID, memberID string) (*HandoverLink, error) {
	link, err := a.findExisting(ctx, memberID)
	if err != nil {
		return nil, err
	}
	if link != nil || a.svc == nil {
		return link, nil
	}
	// Start a scoped role_removed handover so the WP-183 devinfo_recipient item exists and links cleanly.
	h, serr := a.svc.StartHandover(ctx, handover.StartInput{
		ActorID:       actorID,
		MemberID:      memberID,
		Reason:        handover.ReasonRoleRemoved,
		SkipAuthCheck: true,
	})
	if serr != nil {
		// If member has no discoverable resources or handover couldn't auto-start, return nil cleanly.
		return nil, nil
	}
	for _, it := range h.Items {
		if it.Kind == handover.KindDevinfoRecipient {
			return &HandoverLink{
				HandoverID: h.ID,
				ItemID:     it.ID,
				ItemState:  it.State,
			}, nil
		}
	}
	return nil, nil
}

func (a *handoverPortAdapter) findExisting(ctx context.Context, memberID string) (*HandoverLink, error) {
	if a.store == nil {
		return nil, nil
	}
	var link *HandoverLink
	err := a.store.Read(ctx, func(r *store.Reader) error {
		var hID, itID, st string
		qerr := r.QueryRowContext(ctx, `
			SELECT h.id, hi.id, hi.state
			  FROM handover h
			  JOIN handover_item hi ON hi.handover_id = h.id
			 WHERE h.member_id = ? AND hi.kind = 'devinfo_recipient'
			 ORDER BY CASE hi.state WHEN 'todo' THEN 0 ELSE 1 END, h.started_at DESC
			 LIMIT 1`, memberID).Scan(&hID, &itID, &st)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		link = &HandoverLink{HandoverID: hID, ItemID: itID, ItemState: st}
		return nil
	})
	return link, err
}

func (a *handoverPortAdapter) ResolveDevinfoItem(ctx context.Context, actorID string, clientKind identity.ClientKind, itemID, note string) error {
	if a.svc == nil || strings.TrimSpace(itemID) == "" {
		return nil
	}
	_, err := a.svc.ResolveHandoverItem(ctx, handover.ResolveItemInput{
		ActorID:    actorID,
		ClientKind: clientKind,
		ItemID:     itemID,
		Action:     handover.ActionClose,
		Note:       note,
	})
	return err
}

// ---------- Built-in real Git & SQLite inspectors ----------

// GitDevinfoInspector inspects a real local guild-devinfo Git repository (working tree or bare)
// and optional SQLite `devinfo_pins` table.
type GitDevinfoInspector struct {
	DevinfoRepoDir string
	AppRepoDir     string
	Store          *store.Store
	GitBin         string
	MainRef        string // defaults to "HEAD"
}

func (g *GitDevinfoInspector) git() string {
	if strings.TrimSpace(g.GitBin) != "" {
		return g.GitBin
	}
	return "git"
}

func (g *GitDevinfoInspector) ref() string {
	if strings.TrimSpace(g.MainRef) != "" {
		return g.MainRef
	}
	return "HEAD"
}

func (g *GitDevinfoInspector) runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, g.git(), args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (g *GitDevinfoInspector) headSHA(ctx context.Context) (string, error) {
	if strings.TrimSpace(g.DevinfoRepoDir) == "" {
		return "", nil
	}
	return g.runGit(ctx, g.DevinfoRepoDir, "rev-parse", g.ref())
}

func (g *GitDevinfoInspector) readFileAtRef(ctx context.Context, ref, relPath string) ([]byte, bool, error) {
	if strings.TrimSpace(g.DevinfoRepoDir) == "" {
		return nil, false, nil
	}
	cmd := exec.CommandContext(ctx, g.git(), "show", ref+":"+filepath.ToSlash(relPath))
	cmd.Dir = g.DevinfoRepoDir
	out, err := cmd.Output()
	if err != nil {
		return nil, false, nil
	}
	return out, true, nil
}

func (g *GitDevinfoInspector) ReadAppRegistry(ctx context.Context, appKey string) (*devinfo.AppRegistry, string, bool, error) {
	sha, err := g.headSHA(ctx)
	if err != nil || sha == "" {
		return nil, "", false, nil
	}
	raw, ok, err := g.readFileAtRef(ctx, sha, "registry/apps/"+appKey+".yaml")
	if err != nil || !ok {
		return nil, sha, false, err
	}
	var reg devinfo.AppRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, sha, true, fmt.Errorf("checklist: parse registry/apps/%s.yaml: %w", appKey, err)
	}
	return &reg, sha, true, nil
}

func (g *GitDevinfoInspector) IsAppAtPin(ctx context.Context, appKey string) (string, bool, error) {
	if g.Store == nil || strings.TrimSpace(g.DevinfoRepoDir) == "" {
		return "", false, nil
	}
	var pinSHA string
	err := g.Store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `SELECT commit_sha FROM devinfo_pins ORDER BY pinned_at DESC LIMIT 1`).Scan(&pinSHA)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		return qerr
	})
	if err != nil || strings.TrimSpace(pinSHA) == "" {
		return "", false, err
	}
	_, ok, err := g.readFileAtRef(ctx, pinSHA, "registry/apps/"+appKey+".yaml")
	return pinSHA, ok, err
}

func (g *GitDevinfoInspector) HasMatchProfiles(ctx context.Context, teamID string, bundleIDs []string) (bool, string, error) {
	if strings.TrimSpace(g.DevinfoRepoDir) == "" || strings.TrimSpace(teamID) == "" {
		return false, "", nil
	}
	branch := "match/" + strings.TrimSpace(teamID)
	out, err := g.runGit(ctx, g.DevinfoRepoDir, "ls-tree", "-r", "--name-only", branch)
	if err != nil || out == "" {
		return false, fmt.Sprintf("branch %s not found or empty", branch), nil
	}
	files := strings.Split(out, "\n")
	var profiles []string
	for _, f := range files {
		lf := strings.ToLower(strings.TrimSpace(f))
		if strings.HasSuffix(lf, ".mobileprovision") || strings.HasSuffix(lf, ".provisionprofile") {
			profiles = append(profiles, strings.TrimSpace(f))
		}
	}
	if len(profiles) == 0 {
		return false, fmt.Sprintf("no provisioning profiles on %s", branch), nil
	}
	if len(bundleIDs) == 0 {
		return true, fmt.Sprintf("%d profiles on %s", len(profiles), branch), nil
	}
	var missing []string
	for _, bid := range bundleIDs {
		matched := false
		for _, p := range profiles {
			if strings.Contains(p, bid) {
				matched = true
				break
			}
		}
		if !matched {
			missing = append(missing, bid)
		}
	}
	if len(missing) > 0 {
		return false, fmt.Sprintf("missing profiles on %s for: %s", branch, strings.Join(missing, ", ")), nil
	}
	return true, fmt.Sprintf("profiles present on %s for %d bundle IDs", branch, len(bundleIDs)), nil
}

func (g *GitDevinfoInspector) HasAndroidKeystore(ctx context.Context, appKey string, reg *devinfo.AppRegistry) (bool, string, error) {
	sha, err := g.headSHA(ctx)
	if err != nil || sha == "" {
		return false, "", nil
	}
	if reg != nil && reg.Android != nil && strings.TrimSpace(reg.Android.UploadKeystore) != "" {
		if _, ok, _ := g.readFileAtRef(ctx, sha, reg.Android.UploadKeystore); ok {
			return true, fmt.Sprintf("keystore %s present at %s", reg.Android.UploadKeystore, shortSHA(sha)), nil
		}
	}
	raw, ok, err := g.readFileAtRef(ctx, sha, "registry/credentials.yaml")
	if err != nil || !ok {
		return false, "registry/credentials.yaml not found", err
	}
	var creds devinfo.CredentialsRegistry
	if err := yaml.Unmarshal(raw, &creds); err != nil {
		return false, "", err
	}
	for _, c := range creds.Secrets {
		if c.Kind != "android-upload-keystore" {
			continue
		}
		if slices.Contains(c.UsedBy, appKey) || strings.Contains(c.ID, appKey) {
			return true, fmt.Sprintf("keystore %s registered in credentials.yaml at %s", c.ID, shortSHA(sha)), nil
		}
	}
	return false, fmt.Sprintf("no android-upload-keystore entry for %s", appKey), nil
}

func (g *GitDevinfoInspector) HasRecipient(ctx context.Context, memberID, githubLogin string) (devinfo.RecipientEntry, bool, error) {
	sha, err := g.headSHA(ctx)
	if err != nil || sha == "" {
		return devinfo.RecipientEntry{}, false, nil
	}
	raw, ok, err := g.readFileAtRef(ctx, sha, "keys/recipients.yaml")
	if err != nil || !ok {
		return devinfo.RecipientEntry{}, false, err
	}
	var reg devinfo.RecipientsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return devinfo.RecipientEntry{}, false, err
	}
	for _, r := range reg.Recipients {
		if matchesRecipient(r, memberID, githubLogin) {
			return r, true, nil
		}
	}
	return devinfo.RecipientEntry{}, false, nil
}

func (g *GitDevinfoInspector) HasReencryptCommit(ctx context.Context, recipientName, ageKey string, added bool) (string, bool, error) {
	if strings.TrimSpace(g.DevinfoRepoDir) == "" {
		return "", false, nil
	}
	sha, err := g.headSHA(ctx)
	if err != nil || sha == "" {
		return "", false, nil
	}
	// Check .sops.yaml consistency with added/removed recipient key when ageKey is known.
	if sopsRaw, ok, _ := g.readFileAtRef(ctx, sha, ".sops.yaml"); ok && ageKey != "" {
		contains := strings.Contains(string(sopsRaw), ageKey)
		if added && !contains {
			return "", false, nil
		}
		if !added && contains {
			return "", false, nil
		}
	}
	logOut, err := g.runGit(ctx, g.DevinfoRepoDir, "log", "-n", "30", "--format=%H\t%s", g.ref())
	if err != nil || logOut == "" {
		return "", false, nil
	}
	for _, line := range strings.Split(logOut, "\n") {
		commitSHA, subject, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		low := strings.ToLower(subject)
		if strings.Contains(low, "updatekeys") || strings.Contains(low, "re-encrypt") || strings.Contains(low, "reencrypt") {
			return commitSHA, true, nil
		}
		if recipientName != "" && strings.Contains(low, strings.ToLower(recipientName)) && strings.Contains(low, "recipient") {
			return commitSHA, true, nil
		}
	}
	return "", false, nil
}

func (g *GitDevinfoInspector) VerifyDevinfo(ctx context.Context) (devinfo.VerifyReport, error) {
	if strings.TrimSpace(g.DevinfoRepoDir) == "" {
		return devinfo.VerifyReport{OK: false}, nil
	}
	rep, err := devinfo.Verify(ctx, devinfo.VerifyOptions{
		RepoDir: g.DevinfoRepoDir,
	})
	if rep == nil {
		return devinfo.VerifyReport{OK: false}, err
	}
	return *rep, err
}

func (g *GitDevinfoInspector) VerifyAppRepo(ctx context.Context, appKey string) (devinfo.VerifyReport, error) {
	if strings.TrimSpace(g.DevinfoRepoDir) == "" || strings.TrimSpace(g.AppRepoDir) == "" {
		return devinfo.VerifyReport{OK: false}, nil
	}
	rep, err := devinfo.Verify(ctx, devinfo.VerifyOptions{
		RepoDir:    g.DevinfoRepoDir,
		AppRepoDir: g.AppRepoDir,
		AppKey:     appKey,
	})
	if rep == nil {
		return devinfo.VerifyReport{OK: false}, err
	}
	return *rep, err
}

// ListRotationSecrets reads `registry/credentials.yaml` and returns all secrets from the
// ops/devinfo/ROTATION.md offboarding rotation table that a release manager could read.
func (g *GitDevinfoInspector) ListRotationSecrets(ctx context.Context, runStartedAtMs int64, windowsProvider string) ([]RotationItem, error) {
	sha, err := g.headSHA(ctx)
	if err != nil || sha == "" {
		return defaultRotationTable(windowsProvider), nil
	}
	raw, ok, err := g.readFileAtRef(ctx, sha, "registry/credentials.yaml")
	if err != nil || !ok {
		return defaultRotationTable(windowsProvider), nil
	}
	var creds devinfo.CredentialsRegistry
	if err := yaml.Unmarshal(raw, &creds); err != nil {
		return nil, err
	}
	runStart := time.UnixMilli(runStartedAtMs).UTC()
	var items []RotationItem
	for _, c := range creds.Secrets {
		if !isRMOffboardRotationKind(c.Kind, windowsProvider) {
			continue
		}
		rotated := isRotatedAfter(c.LastRotated, runStart)
		items = append(items, RotationItem{
			ID:          c.ID,
			Kind:        c.Kind,
			Path:        c.Path,
			LastRotated: c.LastRotated,
			Rotated:     rotated,
		})
	}
	if len(items) == 0 {
		return defaultRotationTable(windowsProvider), nil
	}
	return items, nil
}

func isRMOffboardRotationKind(kind, windowsProvider string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "match-password", "asc-api-key", "play-service-account", "test-accounts", "partner-center-secret":
		return true
	case "windows-codesign-cert", "windows-pfx-password":
		return strings.EqualFold(strings.TrimSpace(windowsProvider), settings.WindowsProviderLocalPFX)
	default:
		return false
	}
}

func defaultRotationTable(windowsProvider string) []RotationItem {
	items := []RotationItem{
		{ID: "apple/match-password", Kind: "match-password", Reason: "ROTATION.md: rotate MATCH_PASSWORD on RM departure"},
		{ID: "apple/asc-api-keys", Kind: "asc-api-key", Reason: "ROTATION.md: rotate App Store Connect API keys on RM departure"},
		{ID: "android/play/service-account", Kind: "play-service-account", Reason: "ROTATION.md: rotate Google Play service account on RM departure"},
		{ID: "test-accounts", Kind: "test-accounts", Reason: "ROTATION.md: rotate test account credentials on RM departure"},
	}
	if strings.EqualFold(strings.TrimSpace(windowsProvider), settings.WindowsProviderLocalPFX) {
		items = append(items, RotationItem{
			ID:     "windows/signing/local-pfx",
			Kind:   "windows-codesign-cert",
			Reason: "ROTATION.md: rotate Windows PFX password/certificate (local_pfx)",
		})
	}
	return items
}

func isRotatedAfter(lastRotated string, after time.Time) bool {
	s := strings.TrimSpace(lastRotated)
	if s == "" || s == "never" {
		return false
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.After(after)
	}
	if ts, err := time.Parse("2006-01-02", s); err == nil {
		return ts.After(after.Truncate(24 * time.Hour))
	}
	return false
}

// GitAppRepoInspector reads `guild.yaml` from a local app Git repository's default branch.
type GitAppRepoInspector struct {
	RepoDir string
	GitBin  string
	Branch  string // defaults to "HEAD"
}

func (a *GitAppRepoInspector) HasGuildYAML(ctx context.Context, appKey string) (string, bool, error) {
	if strings.TrimSpace(a.RepoDir) == "" {
		return "", false, nil
	}
	gitBin := a.GitBin
	if gitBin == "" {
		gitBin = "git"
	}
	ref := a.Branch
	if ref == "" {
		ref = "HEAD"
	}
	var raw []byte
	var loc string

	cmd := exec.CommandContext(ctx, gitBin, "show", ref+":guild.yaml")
	cmd.Dir = a.RepoDir
	if out, err := cmd.Output(); err == nil {
		raw = out
		shaCmd := exec.CommandContext(ctx, gitBin, "rev-parse", "--short", ref)
		shaCmd.Dir = a.RepoDir
		if shaOut, serr := shaCmd.Output(); serr == nil {
			loc = fmt.Sprintf("guild.yaml@%s", strings.TrimSpace(string(shaOut)))
		} else {
			loc = "guild.yaml@" + ref
		}
	} else {
		// Non-git fixture directory fallback (only if .git does not exist).
		if _, statErr := os.Stat(filepath.Join(a.RepoDir, ".git")); errors.Is(statErr, os.ErrNotExist) {
			if b, rerr := os.ReadFile(filepath.Join(a.RepoDir, "guild.yaml")); rerr == nil {
				raw = b
				loc = "guild.yaml"
			}
		}
	}
	if len(raw) == 0 {
		return "", false, nil
	}
	var gy devinfo.GuildYAML
	if err := yaml.Unmarshal(raw, &gy); err != nil {
		return "", false, nil
	}
	if strings.TrimSpace(gy.Devinfo.App) != strings.TrimSpace(appKey) {
		return "", false, nil
	}
	return loc, true, nil
}

// SQLitePackageJobInspector inspects SQLite table `build_job` for a succeeded `package` job for appKey.
type SQLitePackageJobInspector struct {
	Store *store.Store
}

func (p *SQLitePackageJobInspector) HasSucceededPackageJob(ctx context.Context, appKey string) (string, bool, error) {
	if p == nil || p.Store == nil {
		return "", false, nil
	}
	want := strings.TrimSpace(appKey)
	var jobID string
	err := p.Store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(signing, ''), COALESCE(signing_summary, ''), COALESCE(summary, ''), COALESCE(cmd, '')
			  FROM build_job
			 WHERE kind = 'package' AND state = 'Succeeded'
			 ORDER BY COALESCE(ended_at, enqueued_at) DESC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, signingJSON, signSum, sum, cmd string
			if err := rows.Scan(&id, &signingJSON, &signSum, &sum, &cmd); err != nil {
				return err
			}
			if matchesJobAppKey(want, signingJSON, signSum, sum, cmd) {
				jobID = id
				return nil
			}
		}
		return rows.Err()
	})
	if err != nil {
		return "", false, err
	}
	return jobID, jobID != "", nil
}

func matchesJobAppKey(appKey, signingJSON, signSum, sum, cmd string) bool {
	if appKey == "" {
		return true
	}
	if strings.TrimSpace(signingJSON) != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(signingJSON), &m); err == nil {
			if k, _ := m["app_key"].(string); strings.EqualFold(strings.TrimSpace(k), appKey) {
				return true
			}
			if k, _ := m["app"].(string); strings.EqualFold(strings.TrimSpace(k), appKey) {
				return true
			}
		}
	}
	return strings.Contains(signSum, appKey) || strings.Contains(sum, appKey) || strings.Contains(cmd, appKey)
}

func matchesRecipient(r devinfo.RecipientEntry, memberID, githubLogin string) bool {
	if r.Member != "" && (r.Member == memberID || r.Member == "member:"+memberID || (githubLogin != "" && strings.EqualFold(r.Member, githubLogin))) {
		return true
	}
	if r.Holder != "" && (r.Holder == memberID || r.Holder == "member:"+memberID || (githubLogin != "" && strings.EqualFold(r.Holder, githubLogin))) {
		return true
	}
	if r.Name != "" {
		if r.Name == memberID || r.Name == "rm-"+memberID {
			return true
		}
		if githubLogin != "" && strings.EqualFold(r.Name, "rm-"+githubLogin) {
			return true
		}
	}
	return false
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// Config configures a checklist.Service.
type Config struct {
	Store          *store.Store
	Settings       *settings.Registry
	Policy         *policy.Engine
	Verifier       TokenVerifier
	Audit          AuditSink
	DefinitionsDir string

	Devinfo       DevinfoInspector
	AppRepo       AppRepoInspector
	PackageJobs   PackageJobInspector
	DevAccounts   DevAccountInspector
	GitHubTeamChk GitHubTeamMembershipChecker
	Roles         RoleManager
	Handover      HandoverPort

	Now    func() time.Time
	Logger *slog.Logger
}

// RegisterScheduledHandlers registers periodic checklist auto-detection sweeps on reg.
func (s *Service) RegisterScheduledHandlers(reg ScheduleRegistrar) error {
	if reg == nil {
		return nil
	}
	return reg.RegisterHandler("checklist_detectors_sweep", func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.RunAllOpenDetectors(ctx)
		return err
	})
}
