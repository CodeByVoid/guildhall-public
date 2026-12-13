package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Canonical WP-195 emergency action re-authentication kinds recorded in audit entries (Dev Plan §18.8, WP-195).
const (
	ReauthKindFeishu          = "feishu_reauth"
	ReauthKindSecureEnclave   = "secure_enclave"
	ReauthKindAndroidKeystore = "android_keystore"
	ReauthKindDesktopSession  = "desktop_session"
)

// EmergencyConfirm carries the verified mobile/H5 emergency-action re-authentication proof
// (Dev Plan §22 WP-195 step 1, Master Plan R36).
type EmergencyConfirm struct {
	DeviceID   string
	Client     identity.ClientKind
	ReauthKind string // feishu_reauth | secure_enclave | android_keystore | desktop_session
	ReauthAt   time.Time
	Signature  []byte // raw signature bytes (never logged in audit)
}

// ReauthKindForClient returns the canonical WP-195 audit `reauth_kind` string for kind.
func ReauthKindForClient(kind identity.ClientKind) string {
	switch kind {
	case identity.ClientKindH5:
		return ReauthKindFeishu
	case identity.ClientKindIOS, identity.ClientKindIPadOS:
		return ReauthKindSecureEnclave
	case identity.ClientKindAndroid:
		return ReauthKindAndroidKeystore
	default:
		return ReauthKindDesktopSession
	}
}

// EmergencyAuditDetails formats the canonical WP-195 audit details map containing
// `{actor, device, client, reauth_kind, reauth_at}` plus any non-secret extra metadata.
func EmergencyAuditDetails(sess identity.Session, confirm EmergencyConfirm, extra map[string]any) map[string]any {
	details := make(map[string]any, len(extra)+5)
	for k, v := range extra {
		details[k] = v
	}
	details["actor"] = sess.MemberID
	deviceID := confirm.DeviceID
	if deviceID == "" {
		deviceID = sess.DeviceID
	}
	details["device"] = deviceID
	clientKind := confirm.Client
	if clientKind == "" {
		clientKind = sess.ClientKind
	}
	details["client"] = string(clientKind)
	reauthKind := confirm.ReauthKind
	if reauthKind == "" {
		reauthKind = ReauthKindForClient(clientKind)
	}
	details["reauth_kind"] = reauthKind
	if !confirm.ReauthAt.IsZero() {
		details["reauth_at"] = confirm.ReauthAt.UTC().UnixMilli()
	}
	return details
}

// CheckKillSwitchRole enforces Master Plan R29/R36 & WP-195 Acceptance (d):
// releasing the kill switch for scope "all" (or empty scope) requires super_admin;
// engaging the kill switch or releasing a narrower scope requires admin.
func CheckKillSwitchRole(ctx context.Context, roles RoleChecker, on bool, scope string) error {
	normScope := strings.TrimSpace(scope)
	if normScope == "" {
		normScope = identity.ScopeAll
	}
	if !on && normScope == identity.ScopeAll {
		return RequireRole(ctx, roles, identity.RoleSuperAdmin, identity.ScopeAll)
	}
	return RequireRole(ctx, roles, identity.RoleAdmin, identity.ScopeAll)
}

// EmergencyGuardConfig configures EmergencyGuard.
type EmergencyGuardConfig struct {
	Verifier ReauthVerifierConfig
	Audit    AuditSink
}

// EmergencyGuard enforces WP-195 single-use mobile/H5 emergency-action re-authentication
// proofs (Dev Plan §16.11, §18.8, WP-195) and records canonical audit details for both
// successful executions and refusals.
type EmergencyGuard struct {
	cfg       EmergencyGuardConfig
	mu        sync.Mutex
	usedProof map[string]time.Time
}

// NewEmergencyGuard constructs an EmergencyGuard backed by cfg.
func NewEmergencyGuard(cfg EmergencyGuardConfig) *EmergencyGuard {
	return &EmergencyGuard{
		cfg:       cfg,
		usedProof: make(map[string]time.Time),
	}
}

func (g *EmergencyGuard) now() time.Time {
	if g.cfg.Verifier.Now != nil {
		return g.cfg.Verifier.Now().UTC()
	}
	return time.Now().UTC()
}

// VerifyAndConsume verifies a mobile or H5 emergency-action proof, rejects replayed single-use
// mobile signatures (Dev Plan §16.11, §18.8 step 3), and audits any refusal.
func (g *EmergencyGuard) VerifyAndConsume(
	ctx context.Context,
	sess identity.Session,
	procedure, idempotencyKey string,
	reauth *v1.Reauth,
) (EmergencyConfirm, error) {
	now := g.now()
	confirm := EmergencyConfirm{
		DeviceID:   sess.DeviceID,
		Client:     sess.ClientKind,
		ReauthKind: ReauthKindForClient(sess.ClientKind),
	}

	if !IsMobileOrH5Client(sess.ClientKind) {
		confirm.ReauthAt = now
		return confirm, nil
	}

	if !RequiresReauthOnMobileOrH5(procedure) {
		g.auditRefusal(ctx, sess, confirm, procedure, ReasonDesktopRequired)
		return EmergencyConfirm{}, ErrDesktopRequired()
	}

	proof, err := VerifyEmergencyReauth(ctx, g.cfg.Verifier, sess, procedure, idempotencyKey, reauth)
	if err != nil {
		g.auditRefusal(ctx, sess, confirm, procedure, ReasonReauthRequired)
		return EmergencyConfirm{}, err
	}
	confirm.ReauthAt = proof.At

	// Single-use replay check for cryptographic mobile device-key proofs (iOS Secure Enclave / Android Keystore).
	if sess.ClientKind != identity.ClientKindH5 && reauth != nil {
		fp := emergencyProofFingerprint(sess.DeviceID, procedure, idempotencyKey, reauth.GetUnixMs(), reauth.GetSignature())
		if !g.consumeProofOnce(fp, now) {
			g.auditRefusal(ctx, sess, confirm, procedure, ReasonReauthRequired)
			return EmergencyConfirm{}, ErrReauthRequired(procedure)
		}
		confirm.Signature = append([]byte(nil), reauth.GetSignature()...)
	}

	return confirm, nil
}

// RecordEmergencyAudit appends a canonical WP-195 audit row with `{actor, device, client, reauth_kind, reauth_at}`.
func (g *EmergencyGuard) RecordEmergencyAudit(
	ctx context.Context,
	action, target string,
	sess identity.Session,
	confirm EmergencyConfirm,
	extra map[string]any,
) error {
	if g.cfg.Audit == nil {
		return nil
	}
	return g.cfg.Audit.Record(ctx, AuditEvent{
		Actor:   sess.MemberID,
		Action:  action,
		Target:  target,
		Details: EmergencyAuditDetails(sess, confirm, extra),
		At:      g.now(),
	})
}

func (g *EmergencyGuard) consumeProofOnce(fp string, now time.Time) bool {
	skew := g.cfg.Verifier.ClockSkew
	if skew <= 0 {
		skew = DefaultReauthClockSkew
	}
	expireBefore := now.Add(-2 * skew)

	g.mu.Lock()
	defer g.mu.Unlock()
	for k, seenAt := range g.usedProof {
		if seenAt.Before(expireBefore) {
			delete(g.usedProof, k)
		}
	}
	if _, exists := g.usedProof[fp]; exists {
		return false
	}
	g.usedProof[fp] = now
	return true
}

func (g *EmergencyGuard) auditRefusal(
	ctx context.Context,
	sess identity.Session,
	confirm EmergencyConfirm,
	procedure, reason string,
) {
	if g.cfg.Audit == nil {
		return
	}
	_ = g.cfg.Audit.Record(ctx, AuditEvent{
		Actor:  sess.MemberID,
		Action: "emergency.refused",
		Target: procedure,
		Details: EmergencyAuditDetails(sess, confirm, map[string]any{
			"procedure": procedure,
			"reason":    reason,
		}),
		At: g.now(),
	})
}

func emergencyProofFingerprint(deviceID, procedure, idempotencyKey string, unixMs int64, sig []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(deviceID))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(procedure))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(idempotencyKey))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(strconv.FormatInt(unixMs, 10)))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write(sig)
	return hex.EncodeToString(h.Sum(nil))
}
