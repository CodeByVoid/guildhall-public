package notify

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	tokenPrefixAPNsProd = "apns:production:"
	tokenPrefixAPNsSand = "apns:sandbox:"
	tokenPrefixFCMProd  = "fcm:production:"
	tokenPrefixFCMSand  = "fcm:sandbox:"
)

// AuditSink records non-secret notification lifecycle audit events.
type AuditSink interface {
	RecordTx(ctx context.Context, w *store.Writer, actor, action, target string, details map[string]any) error
}

// AuditLogAdapter adapts *audit.Log to AuditSink.
type AuditLogAdapter struct {
	Log *audit.Log
}

// RecordTx writes an audit row inside an existing SQLite write transaction.
func (a AuditLogAdapter) RecordTx(ctx context.Context, w *store.Writer, actor, action, target string, details map[string]any) error {
	if a.Log == nil {
		return nil
	}
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	_, err := a.Log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  action,
		Target:  target,
		Details: details,
	})
	return err
}

// EncodeStoredPushToken packs provider, environment, and token into SQLite `device.push_token`.
func EncodeStoredPushToken(provider PushProvider, env, token string) (string, error) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return "", wrapWire(ErrInvalidArgument, "push token is required", nil)
	}
	if !provider.Valid() {
		return "", wrapWire(ErrInvalidArgument, fmt.Sprintf("invalid push provider %q", provider), nil)
	}
	normEnv := strings.ToLower(strings.TrimSpace(env))
	switch provider {
	case ProviderAPNs:
		if normEnv == EnvSandbox {
			return tokenPrefixAPNsSand + tok, nil
		}
		return tokenPrefixAPNsProd + tok, nil
	case ProviderAPNsSandbox:
		return tokenPrefixAPNsSand + tok, nil
	case ProviderFCM:
		if normEnv == EnvSandbox {
			return tokenPrefixFCMSand + tok, nil
		}
		return tokenPrefixFCMProd + tok, nil
	default:
		return "", wrapWire(ErrInvalidArgument, fmt.Sprintf("unsupported push provider %q", provider), nil)
	}
}

// DecodeStoredPushToken decodes SQLite `device.push_token`, falling back to platform inference for
// legacy bare tokens written directly during CompleteLogin/Refresh.
func DecodeStoredPushToken(stored, platform string) (PushProvider, string, string, bool) {
	s := strings.TrimSpace(stored)
	if s == "" {
		return "", "", "", false
	}
	switch {
	case strings.HasPrefix(s, tokenPrefixAPNsProd):
		tok := strings.TrimPrefix(s, tokenPrefixAPNsProd)
		return ProviderAPNs, EnvProduction, tok, tok != ""
	case strings.HasPrefix(s, tokenPrefixAPNsSand):
		tok := strings.TrimPrefix(s, tokenPrefixAPNsSand)
		return ProviderAPNsSandbox, EnvSandbox, tok, tok != ""
	case strings.HasPrefix(s, tokenPrefixFCMProd):
		tok := strings.TrimPrefix(s, tokenPrefixFCMProd)
		return ProviderFCM, EnvProduction, tok, tok != ""
	case strings.HasPrefix(s, tokenPrefixFCMSand):
		tok := strings.TrimPrefix(s, tokenPrefixFCMSand)
		return ProviderFCM, EnvSandbox, tok, tok != ""
	}
	// Legacy bare token inference from device.platform.
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "ios", "ipados", "macos":
		return ProviderAPNs, EnvProduction, s, true
	case "android":
		return ProviderFCM, EnvProduction, s, true
	default:
		return "", "", "", false
	}
}

// TokenFingerprint returns a non-reversible short SHA-256 prefix for logs and audit rows so raw
// device push tokens are never logged.
func TokenFingerprint(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:8])
}

// RegisterPushToken stores or replaces the push token on an active, non-revoked device belonging
// to in.MemberID (MeService.RegisterPushToken, C35, WP-223).
func (s *Service) RegisterPushToken(ctx context.Context, in RegisterTokenInput) error {
	memberID := strings.TrimSpace(in.MemberID)
	deviceID := strings.TrimSpace(in.DeviceID)
	if memberID == "" || deviceID == "" {
		return wrapWire(ErrInvalidArgument, "member_id and device_id are required", nil)
	}
	encoded, err := EncodeStoredPushToken(in.Provider, in.Environment, in.Token)
	if err != nil {
		return err
	}

	return s.store.Tx(ctx, func(w *store.Writer) error {
		var (
			ownerID   string
			revokedAt sql.NullInt64
		)
		err := w.QueryRowContext(ctx,
			`SELECT COALESCE(member_id, ''), revoked_at FROM device WHERE id = ?`,
			deviceID,
		).Scan(&ownerID, &revokedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return wrapWire(ErrNotFound, fmt.Sprintf("device %q not found", deviceID), nil)
		}
		if err != nil {
			return fmt.Errorf("notify: query device %s: %w", deviceID, err)
		}
		if ownerID != memberID {
			return wrapWire(ErrPermissionDenied, "device belongs to another member", nil)
		}
		if revokedAt.Valid {
			return wrapWire(ErrDeviceRevoked, "cannot register push token on a revoked device", nil)
		}

		// Clear the same token from any other device row so re-installed apps never duplicate sends.
		if _, err := w.ExecContext(ctx,
			`UPDATE device SET push_token = NULL WHERE id <> ? AND (push_token = ? OR push_token = ?)`,
			deviceID, encoded, strings.TrimSpace(in.Token),
		); err != nil {
			return fmt.Errorf("notify: deduplicate push token: %w", err)
		}

		if _, err := w.ExecContext(ctx,
			`UPDATE device SET push_token = ?, last_seen = ? WHERE id = ?`,
			encoded, s.now().UTC().UnixMilli(), deviceID,
		); err != nil {
			return fmt.Errorf("notify: update device push_token: %w", err)
		}

		if s.audit != nil {
			if err := s.audit.RecordTx(ctx, w, memberID, "notify.token_registered", deviceID, map[string]any{
				"device_id":   deviceID,
				"provider":    string(in.Provider),
				"environment": normalizedEnvFor(in.Provider, in.Environment),
				"token_fp":    TokenFingerprint(strings.TrimSpace(in.Token)),
			}); err != nil {
				return fmt.Errorf("notify: audit token registration: %w", err)
			}
		}
		return nil
	})
}

// UnregisterPushToken removes the push token from a member's device (MeService.UnregisterPushToken).
func (s *Service) UnregisterPushToken(ctx context.Context, memberID, deviceID string) error {
	memberID = strings.TrimSpace(memberID)
	deviceID = strings.TrimSpace(deviceID)
	if memberID == "" || deviceID == "" {
		return wrapWire(ErrInvalidArgument, "member_id and device_id are required", nil)
	}
	return s.store.Tx(ctx, func(w *store.Writer) error {
		var ownerID string
		err := w.QueryRowContext(ctx,
			`SELECT COALESCE(member_id, '') FROM device WHERE id = ?`,
			deviceID,
		).Scan(&ownerID)
		if errors.Is(err, sql.ErrNoRows) {
			return wrapWire(ErrNotFound, fmt.Sprintf("device %q not found", deviceID), nil)
		}
		if err != nil {
			return fmt.Errorf("notify: query device %s: %w", deviceID, err)
		}
		if ownerID != memberID {
			return wrapWire(ErrPermissionDenied, "device belongs to another member", nil)
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE device SET push_token = NULL WHERE id = ?`,
			deviceID,
		); err != nil {
			return fmt.Errorf("notify: clear device push_token: %w", err)
		}
		if s.audit != nil {
			if err := s.audit.RecordTx(ctx, w, memberID, "notify.token_unregistered", deviceID, map[string]any{
				"device_id": deviceID,
			}); err != nil {
				return fmt.Errorf("notify: audit token unregistration: %w", err)
			}
		}
		return nil
	})
}

// RevokeDevice purges push tokens for a revoked device. Implements the device-revocation hook
// called alongside identity.Reauthorizer.RevokeDevice so revoked devices never retain tokens.
func (s *Service) RevokeDevice(ctx context.Context, deviceID string) error {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return nil
	}
	return s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx,
			`UPDATE device SET push_token = NULL WHERE id = ? AND push_token IS NOT NULL`,
			deviceID,
		)
		if err != nil {
			return fmt.Errorf("notify: purge revoked device token %s: %w", deviceID, err)
		}
		affected, _ := res.RowsAffected()
		if affected > 0 && s.audit != nil {
			if err := s.audit.RecordTx(ctx, w, "system", "notify.token_purged", deviceID, map[string]any{
				"device_id": deviceID,
				"reason":    "device_revoked",
			}); err != nil {
				return fmt.Errorf("notify: audit device revocation purge: %w", err)
			}
		}
		return nil
	})
}

// ReauthorizeMember is a no-op hook matching identity.Reauthorizer so notify.Service can be
// composed cleanly in a fan-out Reauthorizer alongside internal/stream.
func (s *Service) ReauthorizeMember(context.Context, string, int64) error { return nil }

// PurgeMemberTokens removes push tokens from all devices owned by memberID (e.g. on deactivation).
func (s *Service) PurgeMemberTokens(ctx context.Context, memberID string) (int64, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return 0, nil
	}
	var purged int64
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx,
			`UPDATE device SET push_token = NULL WHERE member_id = ? AND push_token IS NOT NULL`,
			memberID,
		)
		if err != nil {
			return fmt.Errorf("notify: purge member tokens %s: %w", memberID, err)
		}
		purged, _ = res.RowsAffected()
		if purged > 0 && s.audit != nil {
			if err := s.audit.RecordTx(ctx, w, "system", "notify.token_purged", memberID, map[string]any{
				"member_id": memberID,
				"count":     purged,
				"reason":    "member_deactivated",
			}); err != nil {
				return fmt.Errorf("notify: audit member token purge: %w", err)
			}
		}
		return nil
	})
	return purged, err
}

// DeleteStaleToken deletes a provider-rejected stale token (APNs 410 Unregistered or FCM UNREGISTERED)
// from SQLite so it is never retried.
func (s *Service) DeleteStaleToken(ctx context.Context, deviceID string, provider PushProvider, env, rawToken string) error {
	encoded, err := EncodeStoredPushToken(provider, env, rawToken)
	if err != nil {
		return err
	}
	return s.store.Tx(ctx, func(w *store.Writer) error {
		var (
			res sql.Result
			err error
		)
		if strings.TrimSpace(deviceID) != "" {
			res, err = w.ExecContext(ctx,
				`UPDATE device SET push_token = NULL WHERE id = ? AND (push_token = ? OR push_token = ?)`,
				deviceID, encoded, strings.TrimSpace(rawToken),
			)
		} else {
			res, err = w.ExecContext(ctx,
				`UPDATE device SET push_token = NULL WHERE push_token = ? OR push_token = ?`,
				encoded, strings.TrimSpace(rawToken),
			)
		}
		if err != nil {
			return fmt.Errorf("notify: delete stale push token: %w", err)
		}
		affected, _ := res.RowsAffected()
		if affected > 0 && s.audit != nil {
			target := deviceID
			if target == "" {
				target = "token:" + TokenFingerprint(rawToken)
			}
			if err := s.audit.RecordTx(ctx, w, "system", "notify.token_purged", target, map[string]any{
				"device_id": deviceID,
				"provider":  string(provider),
				"reason":    "unregistered",
				"token_fp":  TokenFingerprint(rawToken),
			}); err != nil {
				return fmt.Errorf("notify: audit stale token purge: %w", err)
			}
		}
		return nil
	})
}

// ListActiveTokensForMember returns all non-revoked device push tokens belonging to an active member.
// Revoked devices (`revoked_at IS NOT NULL`) and deactivated members are always excluded.
func (s *Service) ListActiveTokensForMember(ctx context.Context, memberID string) ([]DeviceToken, string, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return nil, "zh-Hans", nil
	}
	var (
		tokens []DeviceToken
		locale = "zh-Hans"
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var status string
		err := r.QueryRowContext(ctx,
			`SELECT COALESCE(language, 'zh-Hans'), status FROM member WHERE id = ?`,
			memberID,
		).Scan(&locale, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("notify: query member %s: %w", memberID, err)
		}
		locale = normalizeLocale(locale)
		if status != "active" {
			return nil
		}

		rows, err := r.QueryContext(ctx, `
			SELECT id, platform, COALESCE(push_token, '')
			FROM device
			WHERE member_id = ?
			  AND revoked_at IS NULL
			  AND push_token IS NOT NULL
			  AND push_token <> ''
			ORDER BY id ASC`, memberID)
		if err != nil {
			return fmt.Errorf("notify: list active device tokens for %s: %w", memberID, err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var devID, platform, stored string
			if err := rows.Scan(&devID, &platform, &stored); err != nil {
				return err
			}
			prov, env, rawTok, ok := DecodeStoredPushToken(stored, platform)
			if !ok {
				continue
			}
			tokens = append(tokens, DeviceToken{
				DeviceID:    devID,
				MemberID:    memberID,
				Platform:    platform,
				Provider:    prov,
				Environment: env,
				Token:       rawTok,
				Locale:      locale,
			})
		}
		return rows.Err()
	})
	return tokens, locale, err
}

func normalizedEnvFor(provider PushProvider, env string) string {
	if provider == ProviderAPNsSandbox || strings.EqualFold(strings.TrimSpace(env), EnvSandbox) {
		return EnvSandbox
	}
	return EnvProduction
}
