package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// StartMaintenanceInput describes a `SigningService.StartSigningMaintenance` request (WP-122 step 1).
type StartMaintenanceInput struct {
	IdempotencyKey          string
	ActorID                 string
	ClientKind              identity.ClientKind
	Kind                    v1.SigningMaintenanceKind
	AppKey                  string
	Platform                string // "apple" | "android" | "windows"
	TeamID                  string // optional Apple team ID for match/<TEAM>
	MatchType               string // optional: "appstore" | "development" | "adhoc" | "developer_id"
	ASCKeyPath              string // optional devinfo path of ci-app-manager ASC key (NEVER key bytes!)
	Recipient               string // for ADD_RECIPIENT / REMOVE_RECIPIENT
	Reason                  string
	SoloConfirmed           bool
	RequireSoloConfirmation bool
}

// StartMaintenanceResult returns the created two-person request (`pending` or `solo_delayed`).
// The `signing_maintenance` job is NOT queued until a second `release_manager` (or hub owner)
// confirms, OR the 10-minute solo-mode delay matures (R6, R30, WP-180).
type StartMaintenanceResult struct {
	TwoPerson twoperson.Request
	SoloMode  bool
	JobID     string // empty until confirmed or solo-delay sweep executes
}

// ConfirmMaintenanceInput confirms a pending signing maintenance two-person request.
type ConfirmMaintenanceInput struct {
	RequestID  string
	ActorID    string
	ClientKind identity.ClientKind
}

// ConfirmMaintenanceResult returns the confirmed two-person request and the newly queued
// `signing_maintenance` build job.
type ConfirmMaintenanceResult struct {
	TwoPerson twoperson.Request
	JobID     string
	Job       *buildq.Job
}

// StartSigningMaintenance initiates a two-person `signing_maintenance` workflow through WP-180's
// `twoperson.Manager` (R6, R30, WP-122 step 1).
//
// Rules enforced:
//   - Caller must hold `release_manager` on a desktop client.
//   - If another active `release_manager` or the hub `owner` exists, the request enters `pending`
//     and NO `signing_maintenance` job is queued until a second eligible person confirms.
//   - If NO other eligible `release_manager` or `owner` exists (solo hub), the request enters
//     `solo_delayed` with a 10-minute delay; after 10 minutes, `SweepSigningMaintenance` queues
//     the `signing_maintenance` job automatically unless cancelled.
func (s *Service) StartSigningMaintenance(ctx context.Context, in StartMaintenanceInput) (*StartMaintenanceResult, error) {
	if s.twoPerson == nil {
		return nil, wrapWireError(ErrInvalidArgument, "twoperson manager is required for signing maintenance", nil)
	}
	if strings.TrimSpace(in.ActorID) == "" {
		return nil, wrapWireError(ErrInvalidArgument, "actor_id is required", nil)
	}
	kindSlug, err := maintenanceKindSlug(in.Kind)
	if err != nil {
		return nil, err
	}
	if (in.Kind == v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_ADD_RECIPIENT ||
		in.Kind == v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_REMOVE_RECIPIENT) &&
		strings.TrimSpace(in.Recipient) == "" {
		return nil, wrapWireError(ErrInvalidArgument, "recipient is required for recipient maintenance", nil)
	}

	appKey := strings.TrimSpace(in.AppKey)
	platform := strings.ToLower(strings.TrimSpace(in.Platform))
	if platform == "" {
		if in.Kind == v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_WINDOWS_TEST_CERT {
			platform = "windows"
		} else {
			platform = "apple"
		}
	}

	// Resolve Apple team ID and non-secret ci-app-manager ASC key path from pinned devinfo when available.
	teamID := strings.TrimSpace(in.TeamID)
	ascKeyPath := strings.TrimSpace(in.ASCKeyPath)
	devinfoCommit := ""
	if s.devinfoSource != nil {
		if sha, serr := s.devinfoSource.PinnedCommit(ctx); serr == nil {
			devinfoCommit = strings.TrimSpace(sha)
		}
		if teamID == "" && appKey != "" {
			if apps, aerr := s.devinfoSource.ReadAppRegistries(ctx); aerr == nil {
				if app := apps[appKey]; app != nil && app.Apple != nil {
					teamID = strings.TrimSpace(app.Apple.TeamID)
				}
			}
		}
		if ascKeyPath == "" {
			if team, terr := s.devinfoSource.ReadTeamRegistry(ctx); terr == nil && team != nil {
				for _, t := range team.Apple.Teams {
					if teamID == "" || t.TeamID == teamID {
						if teamID == "" {
							teamID = t.TeamID
						}
						if t.ASCKeyID != "" {
							ascKeyPath = fmt.Sprintf("apple/asc-api-keys/%s.p8.sops", t.ASCKeyID)
						}
						break
					}
				}
			}
		}
	}
	if ascKeyPath == "" && platform == "apple" {
		ascKeyPath = "apple/asc-api-keys/ci-app-manager.p8.sops"
	}

	matchType := strings.TrimSpace(in.MatchType)
	if matchType == "" {
		matchType = "appstore"
	}
	matchBranch := ""
	if teamID != "" {
		matchBranch = "match/" + teamID
	}

	target := fmt.Sprintf("signing_maintenance:%s:%s:%s", kindSlug, nonEmpty(appKey, "team"), nonEmpty(in.Recipient, platform))
	summary := fmt.Sprintf("Signing maintenance (%s) for %s (%s)", kindSlug, nonEmpty(appKey, "team"), platform)
	reason := nonEmpty(in.Reason, "scheduled signing maintenance")

	// Strictly non-secret metadata keys (passes twoperson.ValidatePayloadNoSecrets!).
	payload := map[string]any{
		"maintenance_kind": kindSlug,
		"app_key":          appKey,
		"platform":         platform,
		"team_id":          teamID,
		"match_type":       matchType,
		"match_branch":     matchBranch,
		"asc_key_ref":      ascKeyPath, // devinfo path reference only (never secret material)
		"recipient":        strings.TrimSpace(in.Recipient),
		"devinfo_commit":   devinfoCommit,
		"idempotency_key":  strings.TrimSpace(in.IdempotencyKey),
	}

	tpReq, err := s.twoPerson.Request(ctx, twoperson.RequestInput{
		Action:                  twoperson.ActionSigningMaintenance,
		Target:                  target,
		Summary:                 summary,
		Reason:                  reason,
		Payload:                 payload,
		InitiatorID:             in.ActorID,
		ClientKind:              in.ClientKind,
		SoloConfirmed:           in.SoloConfirmed,
		RequireSoloConfirmation: in.RequireSoloConfirmation,
	})
	if err != nil {
		return nil, mapTwoPersonError(err)
	}

	return &StartMaintenanceResult{
		TwoPerson: tpReq,
		SoloMode:  tpReq.State == twoperson.StateSoloDelayed,
	}, nil
}

// ConfirmSigningMaintenance records the second person's confirmation (a second `release_manager`
// or the hub `owner`; NEVER the initiator) and queues the `signing_maintenance` job.
func (s *Service) ConfirmSigningMaintenance(ctx context.Context, in ConfirmMaintenanceInput) (*ConfirmMaintenanceResult, error) {
	if s.twoPerson == nil {
		return nil, wrapWireError(ErrInvalidArgument, "twoperson manager is required", nil)
	}
	tpReq, err := s.twoPerson.Confirm(ctx, twoperson.ConfirmInput{
		RequestID:  in.RequestID,
		ActorID:    in.ActorID,
		ClientKind: in.ClientKind,
	})
	if err != nil {
		return nil, mapTwoPersonError(err)
	}

	jobID, _ := s.MaintenanceJobForRequest(tpReq.ID)
	var job *buildq.Job
	if jobID != "" && s.buildq != nil {
		job, _ = s.buildq.GetJob(ctx, jobID)
	}
	return &ConfirmMaintenanceResult{
		TwoPerson: tpReq,
		JobID:     jobID,
		Job:       job,
	}, nil
}

// CancelSigningMaintenance cancels a pending or solo_delayed signing maintenance request.
func (s *Service) CancelSigningMaintenance(ctx context.Context, requestID, actorID, reason string, clientKind identity.ClientKind) (twoperson.Request, error) {
	if s.twoPerson == nil {
		return twoperson.Request{}, wrapWireError(ErrInvalidArgument, "twoperson manager is required", nil)
	}
	req, err := s.twoPerson.Cancel(ctx, twoperson.CancelInput{
		RequestID:  requestID,
		ActorID:    actorID,
		Reason:     reason,
		ClientKind: clientKind,
	})
	if err != nil {
		return twoperson.Request{}, mapTwoPersonError(err)
	}
	return req, nil
}

// SweepSigningMaintenance expires overdue pending requests and executes matured solo-mode
// `signing_maintenance` requests whose 10-minute delay has elapsed.
func (s *Service) SweepSigningMaintenance(ctx context.Context) (twoperson.SweepReport, error) {
	if s.twoPerson == nil {
		return twoperson.SweepReport{}, wrapWireError(ErrInvalidArgument, "twoperson manager is required", nil)
	}
	return s.twoPerson.Sweep(ctx)
}

// MaintenanceJobForRequest returns the `build_job.id` created when two-person request reqID
// completed (either via second-person confirmation or solo-mode sweep).
func (s *Service) MaintenanceJobForRequest(reqID string) (string, bool) {
	s.maintMu.RLock()
	jobID, ok := s.maintJobsByTP[strings.TrimSpace(reqID)]
	s.maintMu.RUnlock()
	return jobID, ok && jobID != ""
}

// signingMaintenanceExecutor returns the twoperson.ActionExecutor bound to
// `twoperson.ActionSigningMaintenance`. Inside `ExecuteTx`, it records the hash-chained
// `signing.maintenance` audit row; inside `afterCommit` (outside the writer tx so SQLite never
// deadlocks on nested writes), it submits the pre-approved `buildq.KindSigningMaintenance` job
// and plans the `apple.signing_maintenance` outbox intent.
func (s *Service) signingMaintenanceExecutor() twoperson.ActionExecutor {
	return twoperson.ActionExecutorFunc(func(ctx context.Context, w *store.Writer, req twoperson.Request) (string, func(context.Context), error) {
		maintKind := mapStr(req.Payload, "maintenance_kind")
		appKey := mapStr(req.Payload, "app_key")
		platform := nonEmpty(mapStr(req.Payload, "platform"), "apple")
		teamID := mapStr(req.Payload, "team_id")
		matchType := nonEmpty(mapStr(req.Payload, "match_type"), "appstore")
		matchBranch := mapStr(req.Payload, "match_branch")
		ascKeyPath := mapStr(req.Payload, "asc_key_ref")
		recipient := mapStr(req.Payload, "recipient")
		devinfoCommit := mapStr(req.Payload, "devinfo_commit")
		idemKey := mapStr(req.Payload, "idempotency_key")

		soloMode := strings.TrimSpace(req.SecondID) == ""
		approvers := []string{req.InitiatorID}
		if !soloMode {
			approvers = append(approvers, req.SecondID)
		}

		cmdStr := buildMaintenanceCommand(maintKind, matchType, matchBranch, recipient)

		if s.audit != nil {
			if _, err := s.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  nonEmpty(req.SecondID, req.InitiatorID),
				Action: AuditActionSigningMaintenance,
				Target: req.ID,
				Details: map[string]any{
					"two_person_request_id": req.ID,
					"maintenance_kind":      maintKind,
					"app_key":               appKey,
					"platform":              platform,
					"team_id":               teamID,
					"match_type":            matchType,
					"match_branch":          matchBranch,
					"asc_key_path":          ascKeyPath, // path only, never key material
					"recipient":             recipient,
					"approvers":             approvers,
					"solo_mode":             soloMode,
					"actions":               []string{maintKind},
					"reason":                req.Reason,
				},
				At: s.now().UTC().UnixMilli(),
			}); err != nil {
				return "", nil, fmt.Errorf("release: audit signing.maintenance: %w", err)
			}
		}

		afterCommit := func(cbCtx context.Context) {
			if s.buildq == nil {
				return
			}
			// Submit non-readonly signing_maintenance job to buildq (already approved by two-person or solo delay).
			job, err := s.buildq.Submit(cbCtx, buildq.SubmitSpec{
				IdempotencyKey: nonEmpty(idemKey, "maint:"+req.ID),
				Kind:           buildq.KindSigningMaintenance,
				InitiatorID:    req.InitiatorID,
				Priority:       buildq.PriorityMaintenance,
				Cmd:            cmdStr,
				Title:          fmt.Sprintf("signing_maintenance %s (%s)", maintKind, nonEmpty(appKey, platform)),
				NeedsSigning:   true,
				AppKey:         appKey,
				Platform:       platform,
				PreApproved:    true,
				Signing: &buildq.SigningInfo{
					AppKey:        appKey,
					Platform:      platform,
					Method:        maintKind,
					DevinfoCommit: devinfoCommit,
					Label:         "signed",
				},
			})
			if err != nil {
				s.logger.Error("release: failed to queue confirmed signing_maintenance job",
					"two_person_id", req.ID, "err", err)
				return
			}

			s.maintMu.Lock()
			s.maintJobsByTP[req.ID] = job.ID
			s.maintMu.Unlock()

			// Persist job_approval rows + link result + plan apple.signing_maintenance outbox intent.
			nowMs := s.now().UTC().UnixMilli()
			_ = s.store.Tx(cbCtx, func(w2 *store.Writer) error {
				for idx, approver := range approvers {
					role := string(identity.RoleReleaseManager)
					if idx == 1 && approver != "" {
						if actor, lerr := s.roles.LoadActor(cbCtx, approver); lerr == nil && actor.IsOwner {
							role = "owner"
						}
					}
					_, _ = w2.ExecContext(cbCtx, `
						INSERT OR IGNORE INTO job_approval (job_id, approver_id, role, at)
						VALUES (?, ?, ?, ?)`, job.ID, approver, role, nowMs)
				}
				_, _ = w2.ExecContext(cbCtx,
					`UPDATE two_person_request SET result = ? WHERE id = ?`,
					"job:"+job.ID, req.ID)

				if s.outbox != nil {
					if _, exists := s.outbox.Registry().Lookup(KindAppleSigningMaintenance); exists {
						raw, merr := json.Marshal(MaintenanceOutboxPayload{
							JobID:           job.ID,
							TwoPersonReqID:  req.ID,
							MaintenanceKind: maintKind,
							AppKey:          appKey,
							Platform:        platform,
							TeamID:          teamID,
							MatchType:       matchType,
							MatchBranch:     matchBranch,
							ASCKeyPath:      ascKeyPath,
							Recipient:       recipient,
							Reason:          req.Reason,
							Approvers:       approvers,
							SoloMode:        soloMode,
						})
						if merr == nil && ValidateUploadPayloadNoSecrets(raw) == nil {
							_, _ = s.outbox.Plan(cbCtx, w2, outbox.PlanRequest{
								OriginKind:     "build_job",
								OriginID:       job.ID,
								InitiatorID:    req.InitiatorID,
								Kind:           KindAppleSigningMaintenance,
								Target:         fmt.Sprintf("match:%s:%s", nonEmpty(teamID, "default"), maintKind),
								IdemKey:        "apple.signing_maintenance:" + req.ID,
								Payload:        raw,
								ManualDispatch: true,
							})
						}
					}
				}
				return nil
			})
		}

		resultStr := fmt.Sprintf("approved:%s", maintKind)
		if soloMode {
			resultStr = fmt.Sprintf("solo_approved:%s", maintKind)
		}
		return resultStr, afterCommit, nil
	})
}

func buildMaintenanceCommand(maintKind, matchType, matchBranch, recipient string) string {
	branchFlag := ""
	if matchBranch != "" {
		branchFlag = " --git_branch " + matchBranch
	}
	// Non-readonly fastlane match using the ci-app-manager ASC API key (Master Plan Part 22.10, Dev Plan §21.10).
	switch maintKind {
	case "match_renew":
		return fmt.Sprintf("fastlane match %s --force%s --api_key_profile ci-app-manager", matchType, branchFlag)
	case "match_nuke_and_renew":
		return fmt.Sprintf("fastlane match nuke %s%s && fastlane match %s --force%s --api_key_profile ci-app-manager", matchType, branchFlag, matchType, branchFlag)
	case "add_recipient":
		return fmt.Sprintf("devinfo recipients update --add %s", recipient)
	case "remove_recipient":
		return fmt.Sprintf("devinfo recipients update --remove %s", recipient)
	case "rotate_key":
		return "guild-signer maintenance rotate-key --api_key_profile ci-app-manager"
	case "windows_test_cert":
		return "guild-signer maintenance windows-test-cert"
	default:
		return fmt.Sprintf("fastlane match %s --force%s --api_key_profile ci-app-manager", matchType, branchFlag)
	}
}

func maintenanceKindSlug(k v1.SigningMaintenanceKind) (string, error) {
	switch k {
	case v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_MATCH_RENEW:
		return "match_renew", nil
	case v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_MATCH_NUKE_AND_RENEW:
		return "match_nuke_and_renew", nil
	case v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_ADD_RECIPIENT:
		return "add_recipient", nil
	case v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_REMOVE_RECIPIENT:
		return "remove_recipient", nil
	case v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_ROTATE_KEY:
		return "rotate_key", nil
	case v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_WINDOWS_TEST_CERT:
		return "windows_test_cert", nil
	default:
		return "", wrapWireError(ErrInvalidArgument, fmt.Sprintf("invalid signing maintenance kind %v", k), nil)
	}
}

func mapTwoPersonError(err error) error {
	if err == nil {
		return nil
	}
	switch twoperson.ReasonOf(err) {
	case twoperson.ReasonSelfConfirm:
		return wrapWireError(ErrSelfConfirm, err.Error(), err)
	case twoperson.ReasonReleaseManagerRequired:
		return wrapWireError(ErrReleaseManagerRequired, err.Error(), err)
	case twoperson.ReasonDesktopRequired:
		return wrapWireError(ErrDesktopRequired, err.Error(), err)
	case twoperson.ReasonTwoPersonPending:
		return wrapWireError(ErrTwoPersonPending, err.Error(), err)
	default:
		if errors.Is(err, twoperson.ErrNotFound) {
			return wrapWireError(ErrNotFound, err.Error(), err)
		}
		if errors.Is(err, twoperson.ErrInvalidArgument) {
			return wrapWireError(ErrInvalidArgument, err.Error(), err)
		}
		return err
	}
}

func mapStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
