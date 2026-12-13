package membercli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/membercli"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type recordingDevinfoPRCreator struct {
	inputs []membercli.OpenRecipientPRInput
	nextNo int
}

func (r *recordingDevinfoPRCreator) OpenRecipientPR(_ context.Context, in membercli.OpenRecipientPRInput) (membercli.OpenedPR, error) {
	r.nextNo++
	r.inputs = append(r.inputs, in)
	files := make([]string, 0, len(in.Files))
	for k := range in.Files {
		files = append(files, k)
	}
	return membercli.OpenedPR{
		Number:     r.nextNo,
		URL:        fmt.Sprintf("https://github.com/team/guild-devinfo/pull/%d", r.nextNo),
		HeadBranch: in.HeadBranch,
		BaseBranch: in.BaseBranch,
		Title:      in.Title,
		Body:       in.Body,
		Files:      files,
	}, nil
}

type recordingTokenRevoker struct {
	revokedFor []string
}

func (r *recordingTokenRevoker) RevokeMemberTokens(_ context.Context, memberID string) (membercli.RevokedTokensSummary, error) {
	r.revokedFor = append(r.revokedFor, memberID)
	return membercli.RevokedTokensSummary{
		FeishuTokensRevoked: 1,
		GitHubTokensRevoked: 1,
	}, nil
}

func writeFixtureDevinfoRepo(t *testing.T, memberID string) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	mustWrite("keys/recipients.yaml", fmt.Sprintf(`recipients:
  - name: hub
    age: age1hub00000000000000000000000000000000000000000000000000000000
    role: hub
    added: "2026-01-01"
  - name: rm-alice
    age: age1alice000000000000000000000000000000000000000000000000000000
    role: release_manager
    member: %s
    holder: Alice Chen
    added: "2026-03-01"
`, memberID))

	mustWrite(".sops.yaml", `creation_rules:
  - path_regex: ^apple/.*\.sops(\.yaml|\.p8)?$
    age: age1hub00000000000000000000000000000000000000000000000000000000,age1alice000000000000000000000000000000000000000000000000000000
  - path_regex: ^android/.*\.sops(\.yaml|\.jks)?$
    age: age1hub00000000000000000000000000000000000000000000000000000000,age1alice000000000000000000000000000000000000000000000000000000
  - path_regex: ^internal-only/.*\.sops\.yaml$
    age: age1hub00000000000000000000000000000000000000000000000000000000
`)

	mustWrite("registry/credentials.yaml", `secrets:
  - id: asc_api_key
    kind: apple_asc_api_key
    path: apple/asc/key.p8.sops
    owner: rm-alice
    created: "2026-01-10"
    expires: "2027-01-10"
    rotate_every: "365d"
    used_by: ["guild-hall"]
    last_rotated: "2026-01-10"
  - id: play_service_account
    kind: google_play_service_account
    path: android/play/service-account.sops.yaml
    owner: rm-alice
    created: "2026-02-01"
    expires: "2027-02-01"
    rotate_every: "365d"
    used_by: ["guild-hall"]
    last_rotated: "2026-02-01"
  - id: hub_only_token
    kind: internal_token
    path: internal-only/token.sops.yaml
    owner: hub
    created: "2026-01-01"
    expires: "2027-01-01"
    rotate_every: "365d"
    used_by: ["hub"]
    last_rotated: "2026-01-01"
`)
	return dir
}

// TestWP504AcceptanceMemberAddAndRemoveRevokesDevicesAndOpensDevinfoPR verifies Dev Plan §22.8 WP-504:
//  1. AddMember calls ProvisionMember RPC, prints Tailscale ACL tag diff (`tag:guildhall-member`),
//     GitHub org invite commands, and onboarding checklist card.
//  2. RemoveMember calls DeactivateMember + GetHandover RPCs, revokes all member devices within
//     1 minute (verified in SQLite `device` table!), revokes brokered tokens, computes Tailscale
//     ACL removal diff + `sops updatekeys` plan + secret rotation list (listing ONLY credentials
//     the removed recipient could decrypt), and opens the devinfo recipient-change PR!
func TestWP504AcceptanceMemberAddAndRemoveRevokesDevicesAndOpensDevinfoPR(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	clk := testkit.NewClock(now)

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	sessionKey := make([]byte, 32)
	for i := range sessionKey {
		sessionKey[i] = byte(i + 1)
	}
	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey: sessionKey,
	}, identity.Deps{
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}

	ownerRes, err := idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName:       "Guild Hall Team",
		FeishuOpenID:  "ou_owner",
		FeishuUnionID: "on_owner",
		Name:          "Hub Owner",
		Language:      "en",
	})
	if err != nil {
		t.Fatalf("InitOwner: %v", err)
	}
	ownerID := ownerRes.Member.ID

	// Seed a project for project-scoped developer role grant (R29 V6-1).
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO project (id, org_id, name, stage, created_at)
			SELECT 'prj_app', id, 'Guild App', 'development', ? FROM organization LIMIT 1`, clk.UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	hndSvc, err := handover.New(st, handover.Config{}, handover.Deps{
		Policy: handover.NewPolicyAuthorizer(pol),
		Audit:  handover.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("handover.New: %v", err)
	}

	memSvc, err := members.New(st, idSvc, members.Config{}, members.Deps{
		Handover: hndSvc,
		Audit:    members.NewAuditLogSink(aud),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("members.New: %v", err)
	}

	prCreator := &recordingDevinfoPRCreator{}
	tokRevoker := &recordingTokenRevoker{}

	// 1. AddMember via WP-504 CLI backend (invokes ProvisionMember).
	sendInvite := false
	cliAdd, err := membercli.New(membercli.Deps{
		Members:   membercli.NewMembersServiceAdapter(memSvc),
		Handovers: membercli.NewHandoverServiceAdapter(hndSvc),
		Tokens:    tokRevoker,
		DevinfoPR: prCreator,
		Audit:     membercli.NewAuditAdapter(aud),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("membercli.New: %v", err)
	}

	addRes, err := cliAdd.AddMember(ctx, membercli.AddMemberInput{
		ActorID:       ownerID,
		FeishuOpenID:  "ou_alice",
		FeishuUnionID: "on_alice",
		Name:          "Alice Chen",
		Email:         "alice@example.com",
		Language:      "en",
		Roles: []members.RoleGrantSpec{
			{Role: identity.RoleDeveloper, Scope: "project:prj_app"},
			{Role: identity.RoleReleaseManager, Scope: identity.ScopeAll},
		},
		ProjectIDs:  []string{"prj_app"},
		GitHubOrg:   "team-org",
		GitHubLogin: "alice-dev",
		TailnetUser: "alice@example.com",
		SendInvite:  &sendInvite,
		Locale:      "en",
	})
	if err != nil {
		t.Fatalf("AddMember: %v", err)
	}
	if !addRes.Created || addRes.Member.Status != "invited" {
		t.Fatalf("expected invited member created, got created=%v status=%q", addRes.Created, addRes.Member.Status)
	}
	if addRes.TailscaleDiff.Tag != membercli.TailscaleMemberTag || len(addRes.TailscaleDiff.DiffLines) == 0 {
		t.Fatalf("unexpected Tailscale add diff: %+v", addRes.TailscaleDiff)
	}
	if len(addRes.GitHubPlan.Commands) == 0 {
		t.Fatalf("expected GitHub invite commands")
	}

	aliceID := addRes.Member.ID

	// Simulate Alice activating and registering 2 devices (macOS + iOS) in SQLite.
	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `UPDATE member SET status = 'active', github_login = 'alice-dev' WHERE id = ?`, aliceID); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO device (id, member_id, platform, app_version, refresh_hash, last_seen, revoked_at) VALUES
			  ('dev_alice_mac', ?, 'macos', '1.0.0', 'hash_mac', ?, NULL),
			  ('dev_alice_ios', ?, 'ios',   '1.0.0', 'hash_ios', ?, NULL)`,
			aliceID, nowMs, aliceID, nowMs); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed active alice devices: %v", err)
	}

	// Prepare fixture guild-devinfo checkout referencing Alice's member ID.
	devinfoDir := writeFixtureDevinfoRepo(t, aliceID)

	cliRemove, err := membercli.New(membercli.Deps{
		Members:   membercli.NewMembersServiceAdapter(memSvc),
		Handovers: membercli.NewHandoverServiceAdapter(hndSvc),
		Tokens:    tokRevoker,
		Devinfo:   membercli.FSDevinfoSource{RepoDir: devinfoDir},
		DevinfoPR: prCreator,
		Audit:     membercli.NewAuditAdapter(aud),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("membercli.New(remove): %v", err)
	}

	// 2. Acceptance: RemoveMember revokes devices within 1 minute and opens the devinfo PR!
	rmRes, err := cliRemove.RemoveMember(ctx, membercli.RemoveMemberInput{
		ActorID:     ownerID,
		MemberID:    aliceID,
		Reason:      "left team",
		ConfirmName: "Alice Chen",
		GitHubOrg:   "team-org",
		GitHubTeams: []string{"release-managers", "engineers"},
		TailnetUser: "alice@example.com",
		Locale:      "en",
	})
	if err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}

	if rmRes.Member.Status != "deactivated" {
		t.Fatalf("expected member deactivated, got %q", rmRes.Member.Status)
	}
	if rmRes.RevokedDevices != 2 {
		t.Fatalf("expected 2 revoked devices, got %d", rmRes.RevokedDevices)
	}
	if rmRes.RevocationDuration >= time.Minute {
		t.Fatalf("device revocation took %v, want < 1m", rmRes.RevocationDuration)
	}

	// Verify directly in SQLite `device` table that 0 unrevoked devices remain for Alice!
	var activeDevices int
	if err := st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM device WHERE member_id = ? AND revoked_at IS NULL`, aliceID).Scan(&activeDevices)
	}); err != nil {
		t.Fatalf("query active devices: %v", err)
	}
	if activeDevices != 0 {
		t.Fatalf("expected 0 active devices remaining in SQLite, got %d", activeDevices)
	}

	// Verify GetHandover returned Alice's handover.
	if rmRes.HandoverID == "" || rmRes.Handover == nil || rmRes.Handover.ID != rmRes.HandoverID {
		t.Fatalf("expected handover fetched via GetHandover, got id=%q handover=%+v", rmRes.HandoverID, rmRes.Handover)
	}

	// Verify token broker revocation ran.
	if len(tokRevoker.revokedFor) != 1 || tokRevoker.revokedFor[0] != aliceID {
		t.Fatalf("expected token broker revocation for %s, got %v", aliceID, tokRevoker.revokedFor)
	}

	// Verify devinfo recipient removal PR was opened with sops updatekeys plan & secret rotation list!
	if rmRes.DevinfoChange == nil || rmRes.DevinfoChange.PR == nil {
		t.Fatalf("expected devinfo recipient removal PR to be opened, got %+v", rmRes.DevinfoChange)
	}
	if len(prCreator.inputs) != 1 {
		t.Fatalf("expected 1 devinfo PR opened, got %d", len(prCreator.inputs))
	}
	prIn := prCreator.inputs[0]
	if !strings.HasPrefix(prIn.HeadBranch, "proposal/remove-recipient-") {
		t.Fatalf("unexpected PR branch %q", prIn.HeadBranch)
	}
	if strings.Contains(prIn.Files["keys/recipients.yaml"], "age1alice") {
		t.Fatalf("removed recipient still present in keys/recipients.yaml: %s", prIn.Files["keys/recipients.yaml"])
	}
	if strings.Contains(prIn.Files[".sops.yaml"], "age1alice") {
		t.Fatalf("removed recipient still present in .sops.yaml: %s", prIn.Files[".sops.yaml"])
	}
	// Alice could read apple/asc/key.p8.sops and android/play/service-account.sops.yaml, NOT internal-only/token.sops.yaml!
	if len(rmRes.DevinfoChange.RotationList) != 2 {
		t.Fatalf("expected 2 secrets in rotation list, got %d: %+v", len(rmRes.DevinfoChange.RotationList), rmRes.DevinfoChange.RotationList)
	}
	if len(rmRes.DevinfoChange.UpdateKeys.Commands) != 2 {
		t.Fatalf("expected 2 sops updatekeys commands, got %v", rmRes.DevinfoChange.UpdateKeys.Commands)
	}

	// Verify checklist card rendered with key offboarding artifacts.
	cardBytes, _ := json.Marshal(rmRes.ChecklistCard)
	for _, want := range []string{aliceID, rmRes.HandoverID, rmRes.DevinfoChange.PR.URL, "sops updatekeys"} {
		if !strings.Contains(string(cardBytes), want) {
			t.Fatalf("offboarding checklist card missing %q: %s", want, string(cardBytes))
		}
	}
}
