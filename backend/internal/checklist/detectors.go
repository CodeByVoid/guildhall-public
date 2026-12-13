package checklist

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
)

type detectorOutcome struct {
	Changed bool
	Status  StepStatus
	Detail  string
}

type detectContext struct {
	run               *Run
	actorID           string
	clientKind        identity.ClientKind
	memberName        string
	memberEmail       string
	memberGitHubLogin string
	appReg            *devinfo.AppRegistry
	appRegCommit      string
	appRegFound       bool
	windowsProvider   string
	playInternalOn    bool
	precedingComplete bool
}

// evaluateStepDetector executes the hub-side auto-detector for one checklist step.
// Steps already manually marked `done` or `skipped` are preserved unless a detector specifically
// tracks ongoing state (e.g. `revoke_role` moving from `running` to `done` once confirmed).
func (s *Service) evaluateStepDetector(ctx context.Context, dc *detectContext, st Step) (detectorOutcome, error) {
	if !st.AutoDetected || st.Detector == DetectorManual {
		return detectorOutcome{}, nil
	}
	if st.Status == StepDone || st.Status == StepSkipped {
		return detectorOutcome{}, nil
	}

	switch st.Detector {
	// ---------- add_app detectors ----------
	case DetectorDeveloperAccountsConfirmed:
		return s.detectDeveloperAccountsConfirmed(ctx, dc)
	case DetectorDevinfoAppRegistryExists:
		return s.detectAppRegistryExists(dc)
	case DetectorAppleBundleIDsListed:
		return s.detectAppleBundleIDsListed(ctx, dc)
	case DetectorMatchBranchProfilesPresent:
		return s.detectMatchBranchProfiles(ctx, dc)
	case DetectorAndroidKeystorePresent:
		return s.detectAndroidKeystore(ctx, dc)
	case DetectorWindowsIdentityPresent:
		return s.detectWindowsIdentity(dc)
	case DetectorDevinfoPinContainsApp:
		return s.detectDevinfoPinContainsApp(ctx, dc)
	case DetectorAppRepoGuildYAMLPresent:
		return s.detectAppRepoGuildYAML(ctx, dc)
	case DetectorDevinfoVerifyAppRepoGreen:
		return s.detectDevinfoVerifyAppRepo(ctx, dc)
	case DetectorFirstPackageJobSucceeded:
		return s.detectFirstPackageJob(ctx, dc)

	// ---------- add_release_manager detectors ----------
	case DetectorReleaseManagerGrantPresent:
		return s.detectReleaseManagerGrantPresent(ctx, dc)
	case DetectorRecipientInRecipientsYAML:
		return s.detectRecipientInRecipientsYAML(ctx, dc)
	case DetectorReencryptCommitPresent:
		return s.detectReencryptCommitPresent(ctx, dc)
	case DetectorDevinfoVerifyGreen:
		return s.detectDevinfoVerifyGreen(ctx)
	case DetectorGitHubTeamMembershipPresent:
		return s.detectGitHubTeamMembership(ctx, dc, true)

	// ---------- remove_release_manager detectors ----------
	case DetectorReleaseManagerGrantRevoked:
		return s.detectReleaseManagerGrantRevoked(ctx, dc, st)
	case DetectorGitHubTeamMembershipRemoved:
		return s.detectGitHubTeamMembership(ctx, dc, false)
	case DetectorRecipientRemovedAndReencrypt:
		return s.detectRecipientRemovedAndReencrypted(ctx, dc)
	case DetectorSecretsRotatedAfterRemoval:
		return s.detectSecretsRotatedAfterRemoval(ctx, dc)
	case DetectorAccountRolesTransferred:
		return s.detectAccountRolesTransferred(ctx, dc)
	case DetectorHandoverItemResolved:
		return s.detectHandoverItemResolved(ctx, dc, st)

	default:
		return detectorOutcome{}, nil
	}
}

func (s *Service) detectDeveloperAccountsConfirmed(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.devAccounts == nil {
		return detectorOutcome{}, nil
	}
	needApple := true
	teamID := ""
	if dc.appRegFound && dc.appReg != nil {
		needApple = dc.appReg.Apple != nil
		if dc.appReg.Apple != nil {
			teamID = dc.appReg.Apple.TeamID
		}
	}
	if needApple {
		ok, err := s.devAccounts.IsPlatformConfirmed(ctx, "apple", teamID)
		if err != nil {
			return detectorOutcome{}, err
		}
		if !ok {
			return detectorOutcome{}, nil
		}
	}
	if dc.playInternalOn {
		ok, err := s.devAccounts.IsPlatformConfirmed(ctx, "google_play", "")
		if err != nil {
			return detectorOutcome{}, err
		}
		if !ok {
			return detectorOutcome{}, nil
		}
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  "Required developer accounts confirmed",
	}, nil
}

func (s *Service) detectAppRegistryExists(dc *detectContext) (detectorOutcome, error) {
	if !dc.appRegFound {
		return detectorOutcome{}, nil
	}
	detail := fmt.Sprintf("Detected registry/apps/%s.yaml", dc.run.Subject)
	if dc.appRegCommit != "" {
		detail = fmt.Sprintf("Detected registry/apps/%s.yaml at %s", dc.run.Subject, shortSHA(dc.appRegCommit))
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  detail,
	}, nil
}

func (s *Service) detectAppleBundleIDsListed(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if !dc.appRegFound || dc.appReg == nil {
		return detectorOutcome{}, nil
	}
	if dc.appReg.Apple == nil {
		return detectorOutcome{
			Changed: true,
			Status:  StepSkipped,
			Detail:  "Platform not chosen (no Apple section in registry)",
		}, nil
	}
	if s.devAccounts == nil {
		return detectorOutcome{}, nil
	}
	listed, err := s.devAccounts.ListCheckedBundleIDs(ctx, dc.appReg.Apple.TeamID)
	if err != nil {
		return detectorOutcome{}, err
	}
	want := collectAppBundleIDs(dc.appReg.Apple)
	if len(want) == 0 {
		return detectorOutcome{
			Changed: true,
			Status:  StepDone,
			Detail:  "No Apple bundle IDs declared",
		}, nil
	}
	var missing []string
	for _, bid := range want {
		if !slices.Contains(listed, bid) {
			missing = append(missing, bid)
		}
	}
	if len(missing) > 0 {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("All %d bundle IDs listed by Apple check", len(want)),
	}, nil
}

func (s *Service) detectMatchBranchProfiles(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if !dc.appRegFound || dc.appReg == nil {
		return detectorOutcome{}, nil
	}
	if dc.appReg.Apple == nil {
		return detectorOutcome{
			Changed: true,
			Status:  StepSkipped,
			Detail:  "Platform not chosen (no Apple section in registry)",
		}, nil
	}
	if s.devinfo == nil {
		return detectorOutcome{}, nil
	}
	want := collectAppBundleIDs(dc.appReg.Apple)
	found, detail, err := s.devinfo.HasMatchProfiles(ctx, dc.appReg.Apple.TeamID, want)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !found {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  detail,
	}, nil
}

func (s *Service) detectAndroidKeystore(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if !dc.appRegFound || dc.appReg == nil {
		return detectorOutcome{}, nil
	}
	if dc.appReg.Android == nil {
		return detectorOutcome{
			Changed: true,
			Status:  StepSkipped,
			Detail:  "Platform not chosen (no Android section in registry)",
		}, nil
	}
	if s.devinfo == nil {
		return detectorOutcome{}, nil
	}
	found, detail, err := s.devinfo.HasAndroidKeystore(ctx, dc.run.Subject, dc.appReg)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !found {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  detail,
	}, nil
}

func (s *Service) detectWindowsIdentity(dc *detectContext) (detectorOutcome, error) {
	if !dc.appRegFound || dc.appReg == nil {
		return detectorOutcome{}, nil
	}
	if dc.appReg.Windows == nil {
		return detectorOutcome{
			Changed: true,
			Status:  StepSkipped,
			Detail:  "Platform not chosen (no Windows section in registry)",
		}, nil
	}
	if strings.TrimSpace(dc.appReg.Windows.IdentityName) == "" {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("Windows identity %s configured (provider: %s)", dc.appReg.Windows.IdentityName, dc.windowsProvider),
	}, nil
}

func (s *Service) detectDevinfoPinContainsApp(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.devinfo == nil {
		return detectorOutcome{}, nil
	}
	sha, found, err := s.devinfo.IsAppAtPin(ctx, dc.run.Subject)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !found {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("Pinned devinfo commit %s contains registry/apps/%s.yaml", shortSHA(sha), dc.run.Subject),
	}, nil
}

func (s *Service) detectAppRepoGuildYAML(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.appRepo == nil {
		return detectorOutcome{}, nil
	}
	loc, found, err := s.appRepo.HasGuildYAML(ctx, dc.run.Subject)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !found {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("Detected %s with devinfo.app=%s", loc, dc.run.Subject),
	}, nil
}

func (s *Service) detectDevinfoVerifyAppRepo(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.devinfo == nil || s.appRepo == nil {
		return detectorOutcome{}, nil
	}
	// Do not mark verify green before guild.yaml has landed in the app repo!
	if _, hasGuild, err := s.appRepo.HasGuildYAML(ctx, dc.run.Subject); err != nil || !hasGuild {
		return detectorOutcome{}, err
	}
	rep, err := s.devinfo.VerifyAppRepo(ctx, dc.run.Subject)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !rep.OK {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  "devinfo verify --app-repo passed with 0 errors",
	}, nil
}

func (s *Service) detectFirstPackageJob(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.packageJobs == nil {
		return detectorOutcome{}, nil
	}
	jobID, found, err := s.packageJobs.HasSucceededPackageJob(ctx, dc.run.Subject)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !found {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("First package job %s succeeded", jobID),
	}, nil
}

func (s *Service) detectReleaseManagerGrantPresent(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.roles == nil {
		return detectorOutcome{}, nil
	}
	has, err := s.roles.HasReleaseManagerGrant(ctx, dc.run.Subject)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !has {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("Active release_manager grant detected for %s", dc.run.Subject),
	}, nil
}

func (s *Service) detectRecipientInRecipientsYAML(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.devinfo == nil {
		return detectorOutcome{}, nil
	}
	entry, found, err := s.devinfo.HasRecipient(ctx, dc.run.Subject, dc.memberGitHubLogin)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !found {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("Recipient %s present in keys/recipients.yaml", entry.Name),
	}, nil
}

func (s *Service) detectReencryptCommitPresent(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.devinfo == nil {
		return detectorOutcome{}, nil
	}
	entry, found, err := s.devinfo.HasRecipient(ctx, dc.run.Subject, dc.memberGitHubLogin)
	if err != nil || !found {
		return detectorOutcome{}, err
	}
	sha, ok, err := s.devinfo.HasReencryptCommit(ctx, entry.Name, entry.Age, true)
	if err != nil || !ok {
		return detectorOutcome{}, err
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("Re-encryption commit %s verified for %s", shortSHA(sha), entry.Name),
	}, nil
}

func (s *Service) detectDevinfoVerifyGreen(ctx context.Context) (detectorOutcome, error) {
	if s.devinfo == nil {
		return detectorOutcome{}, nil
	}
	rep, err := s.devinfo.VerifyDevinfo(ctx)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !rep.OK {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  "devinfo verify passed with 0 errors",
	}, nil
}

func (s *Service) detectGitHubTeamMembership(ctx context.Context, dc *detectContext, wantPresent bool) (detectorOutcome, error) {
	if s.devAccounts == nil {
		return detectorOutcome{
			Changed: true,
			Status:  StepSkipped,
			Detail:  "GitHub team mirror is off",
		}, nil
	}
	enabled, mirror, err := s.devAccounts.IsTeamMirrorEnabled(ctx)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !enabled {
		return detectorOutcome{
			Changed: true,
			Status:  StepSkipped,
			Detail:  "GitHub team mirror is off",
		}, nil
	}
	if s.ghTeamChk == nil || strings.TrimSpace(dc.memberGitHubLogin) == "" {
		return detectorOutcome{}, nil
	}
	inTeam, err := s.ghTeamChk.IsMemberInTeam(ctx, mirror.Org, mirror.Team, dc.memberGitHubLogin)
	if err != nil {
		return detectorOutcome{}, err
	}
	if wantPresent && inTeam {
		return detectorOutcome{
			Changed: true,
			Status:  StepDone,
			Detail:  fmt.Sprintf("@%s is a member of %s/%s", dc.memberGitHubLogin, mirror.Org, mirror.Team),
		}, nil
	}
	if !wantPresent && !inTeam {
		return detectorOutcome{
			Changed: true,
			Status:  StepDone,
			Detail:  fmt.Sprintf("@%s removed from %s/%s", dc.memberGitHubLogin, mirror.Org, mirror.Team),
		}, nil
	}
	return detectorOutcome{}, nil
}

func (s *Service) detectReleaseManagerGrantRevoked(ctx context.Context, dc *detectContext, st Step) (detectorOutcome, error) {
	if s.roles == nil {
		return detectorOutcome{}, nil
	}
	has, err := s.roles.HasReleaseManagerGrant(ctx, dc.run.Subject)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !has {
		return detectorOutcome{
			Changed: true,
			Status:  StepDone,
			Detail:  fmt.Sprintf("release_manager grant revoked for %s", dc.run.Subject),
		}, nil
	}
	if st.Status == StepRunning && strings.Contains(st.Detail, "two_person") {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{}, nil
}

func (s *Service) detectRecipientRemovedAndReencrypted(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.devinfo == nil {
		return detectorOutcome{}, nil
	}
	_, found, err := s.devinfo.HasRecipient(ctx, dc.run.Subject, dc.memberGitHubLogin)
	if err != nil {
		return detectorOutcome{}, err
	}
	if found {
		return detectorOutcome{}, nil
	}
	name := "rm-" + dc.memberGitHubLogin
	if dc.memberGitHubLogin == "" {
		name = "rm-" + dc.run.Subject
	}
	sha, reencOK, err := s.devinfo.HasReencryptCommit(ctx, name, "", false)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !reencOK {
		return detectorOutcome{}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("Recipient %s removed and secrets re-encrypted at %s", name, shortSHA(sha)),
	}, nil
}

func (s *Service) detectSecretsRotatedAfterRemoval(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.devinfo == nil {
		return detectorOutcome{}, nil
	}
	items, err := s.devinfo.ListRotationSecrets(ctx, dc.run.StartedAt, dc.windowsProvider)
	if err != nil {
		return detectorOutcome{}, err
	}
	if len(items) == 0 {
		return detectorOutcome{
			Changed: true,
			Status:  StepDone,
			Detail:  "No rotatable secrets found for this member",
		}, nil
	}
	var pending []string
	var rotated []string
	for _, it := range items {
		if it.Rotated {
			rotated = append(rotated, it.ID)
		} else {
			pending = append(pending, it.ID)
		}
	}
	if len(pending) == 0 {
		return detectorOutcome{
			Changed: true,
			Status:  StepDone,
			Detail:  fmt.Sprintf("Rotated %d secrets: %s", len(rotated), strings.Join(rotated, ", ")),
		}, nil
	}
	// Record the concrete list of secrets to rotate in step detail while keeping status todo.
	return detectorOutcome{
		Changed: true,
		Status:  StepTodo,
		Detail:  fmt.Sprintf("Secrets to rotate (%d pending): %s", len(pending), strings.Join(pending, ", ")),
	}, nil
}

func (s *Service) detectAccountRolesTransferred(ctx context.Context, dc *detectContext) (detectorOutcome, error) {
	if s.devAccounts == nil {
		return detectorOutcome{
			Changed: true,
			Status:  StepSkipped,
			Detail:  "Not an account holder",
		}, nil
	}
	isHolder, matched, err := s.devAccounts.IsAccountHolderOrOwner(ctx, dc.run.Subject, dc.memberName, dc.memberEmail)
	if err != nil {
		return detectorOutcome{}, err
	}
	if !isHolder {
		return detectorOutcome{
			Changed: true,
			Status:  StepSkipped,
			Detail:  "Not an account holder",
		}, nil
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepTodo,
		Detail:  fmt.Sprintf("Transfer account holder/owner role for: %s", strings.Join(matched, ", ")),
	}, nil
}

func (s *Service) detectHandoverItemResolved(ctx context.Context, dc *detectContext, st Step) (detectorOutcome, error) {
	if s.handover == nil {
		if dc.precedingComplete {
			return detectorOutcome{
				Changed: true,
				Status:  StepDone,
				Detail:  "All offboarding steps completed",
			}, nil
		}
		return detectorOutcome{}, nil
	}
	link, err := s.handover.FindOrStartDevinfoItem(ctx, dc.actorID, dc.run.Subject)
	if err != nil {
		return detectorOutcome{}, err
	}
	if link != nil {
		dc.run.HandoverID = link.HandoverID
		dc.run.HandoverItemID = link.ItemID
	}
	if !dc.precedingComplete {
		if link != nil {
			detail := fmt.Sprintf("Linked handover %s item %s (%s)", link.HandoverID, link.ItemID, link.ItemState)
			if detail != st.Detail {
				return detectorOutcome{
					Changed: true,
					Status:  StepTodo,
					Detail:  detail,
				}, nil
			}
		}
		return detectorOutcome{}, nil
	}
	if link == nil {
		return detectorOutcome{
			Changed: true,
			Status:  StepDone,
			Detail:  "Offboarding complete (no open devinfo_recipient handover item)",
		}, nil
	}
	if link.ItemState == "todo" {
		note := fmt.Sprintf("Resolved via remove_release_manager checklist %s", dc.run.ID)
		if err := s.handover.ResolveDevinfoItem(ctx, dc.actorID, dc.clientKind, link.ItemID, note); err != nil {
			return detectorOutcome{
				Changed: true,
				Status:  StepTodo,
				Detail:  fmt.Sprintf("Linked handover %s item %s awaiting resolution: %v", link.HandoverID, link.ItemID, err),
			}, nil
		}
	}
	return detectorOutcome{
		Changed: true,
		Status:  StepDone,
		Detail:  fmt.Sprintf("Handover %s item %s resolved", link.HandoverID, link.ItemID),
	}, nil
}

func collectAppBundleIDs(apple *devinfo.AppApple) []string {
	if apple == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, bid := range apple.BundleIDs {
		b := strings.TrimSpace(bid)
		if b != "" && !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	for _, ext := range apple.Extensions {
		b := strings.TrimSpace(ext.ID)
		if b != "" && !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) readWindowsProvider(ctx context.Context) string {
	if s.settings == nil {
		return settings.WindowsProviderNone
	}
	v, err := settings.Get[string](ctx, s.settings, settings.KeyWindowsSigningProvider)
	if err != nil || strings.TrimSpace(v) == "" {
		return settings.WindowsProviderNone
	}
	return strings.TrimSpace(v)
}

func (s *Service) readPlayInternalEnabled(ctx context.Context) bool {
	if s.settings == nil {
		return false
	}
	v, err := settings.Get[bool](ctx, s.settings, settings.KeyAndroidPlayInternal)
	if err != nil {
		return false
	}
	return v
}
