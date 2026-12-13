package membercli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
)

// MemberAdminPort calls the core V6 AdminService member RPCs (WP-181).
type MemberAdminPort interface {
	ProvisionMember(ctx context.Context, in members.ProvisionMemberInput) (members.ProvisionMemberResult, error)
	DeactivateMember(ctx context.Context, in members.DeactivateMemberInput) (members.DeactivateMemberResult, error)
}

type membersServiceAdapter struct {
	svc *members.Service
}

// NewMembersServiceAdapter adapts *members.Service onto MemberAdminPort.
func NewMembersServiceAdapter(svc *members.Service) MemberAdminPort {
	if svc == nil {
		return nil
	}
	return membersServiceAdapter{svc: svc}
}

func (a membersServiceAdapter) ProvisionMember(ctx context.Context, in members.ProvisionMemberInput) (members.ProvisionMemberResult, error) {
	return a.svc.ProvisionMember(ctx, in)
}

func (a membersServiceAdapter) DeactivateMember(ctx context.Context, in members.DeactivateMemberInput) (members.DeactivateMemberResult, error) {
	return a.svc.DeactivateMember(ctx, in)
}

// HandoverPort calls the core V6 AdminService handover RPC (WP-183).
type HandoverPort interface {
	GetHandover(ctx context.Context, in handover.GetHandoverInput) (handover.Handover, error)
}

type handoverServiceAdapter struct {
	svc *handover.Service
}

// NewHandoverServiceAdapter adapts *handover.Service onto HandoverPort.
func NewHandoverServiceAdapter(svc *handover.Service) HandoverPort {
	if svc == nil {
		return nil
	}
	return handoverServiceAdapter{svc: svc}
}

func (a handoverServiceAdapter) GetHandover(ctx context.Context, in handover.GetHandoverInput) (handover.Handover, error) {
	return a.svc.GetHandover(ctx, in)
}

// TokenBrokerRevoker revokes external Feishu & GitHub tokens in the token broker when removing a member.
type TokenBrokerRevoker interface {
	RevokeMemberTokens(ctx context.Context, memberID string) (RevokedTokensSummary, error)
}

// DevinfoSnapshot holds the non-secret metadata read from a guild-devinfo repository.
type DevinfoSnapshot struct {
	Recipients  devinfo.RecipientsRegistry
	SOPS        devinfo.SOPSConfig
	Credentials devinfo.CredentialsRegistry
}

// DevinfoRepoSource reads `keys/recipients.yaml`, `.sops.yaml`, and `registry/credentials.yaml`.
type DevinfoRepoSource interface {
	LoadSnapshot(ctx context.Context) (DevinfoSnapshot, error)
}

// FSDevinfoSource reads devinfo metadata files from a local checkout directory.
type FSDevinfoSource struct {
	RepoDir string
}

// LoadSnapshot parses recipients, SOPS config, and credentials index from RepoDir.
func (s FSDevinfoSource) LoadSnapshot(_ context.Context) (DevinfoSnapshot, error) {
	var snap DevinfoSnapshot
	recPath := filepath.Join(s.RepoDir, "keys", "recipients.yaml")
	if raw, err := os.ReadFile(recPath); err == nil {
		if uerr := yaml.Unmarshal(raw, &snap.Recipients); uerr != nil {
			return DevinfoSnapshot{}, fmt.Errorf("membercli: parse %s: %w", recPath, uerr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return DevinfoSnapshot{}, fmt.Errorf("membercli: read %s: %w", recPath, err)
	}

	sopsPath := filepath.Join(s.RepoDir, ".sops.yaml")
	if raw, err := os.ReadFile(sopsPath); err == nil {
		if uerr := yaml.Unmarshal(raw, &snap.SOPS); uerr != nil {
			return DevinfoSnapshot{}, fmt.Errorf("membercli: parse %s: %w", sopsPath, uerr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return DevinfoSnapshot{}, fmt.Errorf("membercli: read %s: %w", sopsPath, err)
	}

	credPath := filepath.Join(s.RepoDir, "registry", "credentials.yaml")
	if raw, err := os.ReadFile(credPath); err == nil {
		if uerr := yaml.Unmarshal(raw, &snap.Credentials); uerr != nil {
			return DevinfoSnapshot{}, fmt.Errorf("membercli: parse %s: %w", credPath, uerr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return DevinfoSnapshot{}, fmt.Errorf("membercli: read %s: %w", credPath, err)
	}
	return snap, nil
}

// OpenRecipientPRInput describes a guild-devinfo recipient change PR to open via the outbox/GitHub App.
type OpenRecipientPRInput struct {
	HeadBranch string
	BaseBranch string
	Title      string
	Body       string
	Files      map[string]string // repo-relative path -> updated file content
}

// DevinfoPRCreator opens a pull request against guild-devinfo for recipient additions/removals.
type DevinfoPRCreator interface {
	OpenRecipientPR(ctx context.Context, in OpenRecipientPRInput) (OpenedPR, error)
}

// TailscaleACLApplier optionally applies a Tailscale ACL diff when a Tailscale API token is configured.
// Per Master Plan Part 23.4, if nil, ACL diffs are printed for an admin to apply.
type TailscaleACLApplier interface {
	ApplyACLDiff(ctx context.Context, diff TailscaleACLDiff) error
}

// AuditSink records optional CLI wrapper audit events (core provisioning/deactivation events remain
// audited by internal/members).
type AuditSink interface {
	Record(ctx context.Context, actor, action, target string, details map[string]any) error
}

type auditAdapter struct {
	log *audit.Log
}

// NewAuditAdapter adapts *audit.Log onto AuditSink.
func NewAuditAdapter(l *audit.Log) AuditSink {
	if l == nil {
		return nil
	}
	return auditAdapter{log: l}
}

func (a auditAdapter) Record(ctx context.Context, actor, action, target string, details map[string]any) error {
	_, err := a.log.Record(ctx, actor, action, target, details)
	return err
}
