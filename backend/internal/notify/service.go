package notify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Options configures notify.Service.
type Options struct {
	Store        *store.Store
	APNs         *APNsSender
	FCM          *FCMSender
	Audit        AuditSink
	NativeScheme string // defaults to "guildhall"
	Logger       *slog.Logger
	Now          func() time.Time
}

// Service owns device push token management, §7.7 notification routing with D2 privacy redaction
// and P15 focus hold, and V6 on-duty alert push delivery (implementing alerts.PushSender).
type Service struct {
	store  *store.Store
	apns   *APNsSender
	fcm    *FCMSender
	audit  AuditSink
	scheme string
	logger *slog.Logger
	now    func() time.Time
}

// Compile-time check: *notify.Service directly implements alerts.PushSender (WP-182 / WP-223).
var _ alerts.PushSender = (*Service)(nil)

// New constructs a notify.Service backed by st.
func New(opts Options) (*Service, error) {
	if opts.Store == nil {
		return nil, errors.New("notify: store is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store:  opts.Store,
		apns:   opts.APNs,
		fcm:    opts.FCM,
		audit:  opts.Audit,
		scheme: normalizeScheme(opts.NativeScheme),
		logger: logger,
		now:    nowFn,
	}, nil
}

// Close shuts down APNs and FCM senders and zeroes all in-memory push signing key material.
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.apns != nil {
		if err := s.apns.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.fcm != nil {
		if err := s.fcm.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// IsNotificationHeld reports whether notifications for memberID are currently held by P15 focus
// status (`member.focus_until > now`). Critical / P0 notifications ALWAYS bypass focus hold
// (Dev Plan §7.7: critical alerts deliver even in Do Not Disturb).
func (s *Service) IsNotificationHeld(ctx context.Context, memberID string, critical bool) (bool, int64, error) {
	if critical {
		return false, 0, nil
	}
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return false, 0, nil
	}
	var focusUntil sql.NullInt64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `SELECT focus_until FROM member WHERE id = ?`, memberID).Scan(&focusUntil)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		return qerr
	})
	if err != nil {
		return false, 0, fmt.Errorf("notify: read member focus_until %s: %w", memberID, err)
	}
	nowMs := s.now().UTC().UnixMilli()
	if focusUntil.Valid && focusUntil.Int64 > nowMs {
		return true, focusUntil.Int64, nil
	}
	return false, 0, nil
}

// SendPush implements alerts.PushSender for V6 on-duty alert push routing (WP-182, WP-223).
//   - Info alerts are never pushed (P18 inbox only).
//   - Warning and critical alerts push to every active device of msg.MemberID (on-duty primary at
//     t=0, backup at escalation step 1, all admins at step 2) with deep link `guildhall://alert/<id>`.
//   - Critical alerts bypass P15 focus hold.
func (s *Service) SendPush(ctx context.Context, msg alerts.PushMessage) error {
	sev := strings.ToLower(strings.TrimSpace(msg.Severity))
	if sev == alerts.SeverityInfo {
		return nil
	}

	isCritical := sev == alerts.SeverityCritical
	pri := PriorityHigh
	if isCritical {
		pri = PriorityCritical
	}

	titleEN := strings.TrimSpace(msg.TitleEN)
	if titleEN == "" {
		titleEN = "Guild Hall Alert"
	}
	titleZH := strings.TrimSpace(msg.TitleZhHans)
	if titleZH == "" {
		titleZH = "百工坊告警"
	}

	bodyEN := formatAlertBody("en", sev, msg.SubjectRef, msg.EscalationLevel)
	bodyZH := formatAlertBody("zh-Hans", sev, msg.SubjectRef, msg.EscalationLevel)

	rep, err := s.NotifyEvent(ctx, NotificationEvent{
		MemberID:        msg.MemberID,
		Kind:            EventAlertRouted,
		Priority:        pri,
		TitleEN:         titleEN,
		TitleZhHans:     titleZH,
		BodyEN:          bodyEN,
		BodyZhHans:      bodyZH,
		AlertID:         msg.AlertID,
		AlertKind:       msg.Kind,
		AlertSeverity:   sev,
		EscalationLevel: msg.EscalationLevel,
		Ref:             msg.AlertID,
		CollapseID:      "alert:" + msg.AlertID,
	})
	if err != nil {
		return err
	}
	if rep.Attempted > 0 && rep.Delivered == 0 && !rep.Held {
		return fmt.Errorf("%w: alert %s push failed for all %d devices of %s",
			ErrDeliveryFailed, msg.AlertID, rep.Attempted, msg.MemberID)
	}
	return nil
}

// NotifyEvent evaluates privacy (D2), P15 focus hold, persists the notification row, and delivers
// push notifications over APNs and/or FCM to every active, non-revoked device of ev.MemberID.
func (s *Service) NotifyEvent(ctx context.Context, ev NotificationEvent) (DispatchReport, error) {
	memberID := strings.TrimSpace(ev.MemberID)
	if memberID == "" {
		return DispatchReport{}, wrapWire(ErrInvalidArgument, "member_id is required", nil)
	}
	if ev.Kind == "" {
		return DispatchReport{}, wrapWire(ErrInvalidArgument, "event kind is required", nil)
	}
	if ev.Kind == EventAlertRouted && strings.EqualFold(strings.TrimSpace(ev.AlertSeverity), alerts.SeverityInfo) {
		return DispatchReport{MemberID: memberID, SkippedInfo: true}, nil
	}

	// Defense-in-depth D2 check: inspect thread table if ThreadID is set so a caller cannot
	// accidentally forget Private=true for a private thread.
	isPrivate := ev.Private || strings.EqualFold(strings.TrimSpace(ev.ThreadVisibility), "private")
	threadCreator := strings.TrimSpace(ev.ThreadCreatorID)
	if strings.TrimSpace(ev.ThreadID) != "" {
		dbVis, dbCreator, err := s.lookupThreadMeta(ctx, ev.ThreadID)
		if err != nil {
			return DispatchReport{}, err
		}
		if dbVis == "private" {
			isPrivate = true
		}
		if threadCreator == "" && dbCreator != "" {
			threadCreator = dbCreator
		}
	}
	// D2: private-thread notifications may ONLY go to the thread creator.
	if isPrivate && threadCreator != "" && threadCreator != memberID {
		return DispatchReport{}, wrapWire(ErrPrivateThread, "cannot notify non-creator about a private thread", nil)
	}

	isCritical := ev.Priority.IsCritical() || strings.EqualFold(strings.TrimSpace(ev.AlertSeverity), alerts.SeverityCritical)
	deepLink := s.buildDeepLink(ev)
	notifID := "ntf_" + ulid.Make().String()

	held, heldUntil, err := s.IsNotificationHeld(ctx, memberID, isCritical)
	if err != nil {
		return DispatchReport{}, err
	}

	ref := strings.TrimSpace(ev.Ref)
	if ref == "" {
		switch {
		case ev.AlertID != "":
			ref = ev.AlertID
		case ev.ThreadID != "":
			ref = ev.ThreadID
		case ev.BuildJobID != "":
			ref = ev.BuildJobID
		case ev.HandoverID != "":
			ref = ev.HandoverID
		}
	}

	state := "unread"
	var heldVal any
	if held {
		state = "held"
		heldVal = heldUntil
	}
	if err := s.recordNotificationRow(ctx, notifID, memberID, string(ev.Kind), ref, state, heldVal); err != nil {
		return DispatchReport{}, err
	}

	report := DispatchReport{
		NotificationID:  notifID,
		MemberID:        memberID,
		DeepLink:        deepLink,
		Held:            held,
		HeldUntil:       heldUntil,
		PrivateRedacted: isPrivate,
	}
	if held {
		return report, nil
	}

	tokens, locale, err := s.ListActiveTokensForMember(ctx, memberID)
	if err != nil {
		return report, err
	}
	if len(tokens) == 0 {
		return report, nil
	}

	payload := s.buildPushPayload(notifID, ev, locale, deepLink, isPrivate, isCritical)

	for _, dev := range tokens {
		report.Attempted++
		outcome := DeliveryOutcome{
			DeviceID:    dev.DeviceID,
			Provider:    dev.Provider,
			Environment: dev.Environment,
		}
		var sendErr error
		switch {
		case dev.Provider.IsAPNs():
			if s.apns == nil {
				sendErr = ErrProviderNotConfigured
			} else {
				sendErr = s.apns.DeliverAPNs(ctx, dev.Token, dev.Environment, payload)
			}
		case dev.Provider == ProviderFCM:
			if s.fcm == nil {
				sendErr = ErrProviderNotConfigured
			} else {
				sendErr = s.fcm.DeliverFCM(ctx, dev.Token, payload)
			}
		default:
			sendErr = ErrProviderNotConfigured
		}

		switch {
		case sendErr == nil:
			outcome.Delivered = true
			report.Delivered++
		case errors.Is(sendErr, ErrUnregisteredToken):
			if purgeErr := s.DeleteStaleToken(ctx, dev.DeviceID, dev.Provider, dev.Environment, dev.Token); purgeErr != nil {
				s.logger.Warn("notify: failed to purge unregistered push token",
					"device_id", dev.DeviceID, "provider", dev.Provider, "err", purgeErr)
			} else {
				outcome.PurgedStale = true
				report.PurgedTokens++
			}
			outcome.Error = sendErr.Error()
		default:
			outcome.Error = sendErr.Error()
			s.logger.Warn("notify: push delivery failed",
				"device_id", dev.DeviceID,
				"provider", dev.Provider,
				"token_fp", TokenFingerprint(dev.Token),
				"err", sendErr)
		}
		report.Outcomes = append(report.Outcomes, outcome)
	}

	return report, nil
}

// GetPreview implements NotificationService.GetPreview (C35): returns a one-line preview for a
// notification while strictly refusing to expose private-thread text (D2).
func (s *Service) GetPreview(ctx context.Context, memberID, notificationID string) (string, error) {
	memberID = strings.TrimSpace(memberID)
	notificationID = strings.TrimSpace(notificationID)
	if memberID == "" || notificationID == "" {
		return "", wrapWire(ErrInvalidArgument, "member_id and notification_id are required", nil)
	}

	var (
		ownerID, kind, ref, locale string
		threadVis, threadTitle     sql.NullString
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `
			SELECT n.member_id, COALESCE(n.kind, ''), COALESCE(n.ref, ''), COALESCE(m.language, 'zh-Hans')
			FROM notification n
			JOIN member m ON m.id = n.member_id
			WHERE n.id = ?`, notificationID,
		).Scan(&ownerID, &kind, &ref, &locale)
		if errors.Is(err, sql.ErrNoRows) {
			return wrapWire(ErrNotFound, fmt.Sprintf("notification %q not found", notificationID), nil)
		}
		if err != nil {
			return fmt.Errorf("notify: read notification %s: %w", notificationID, err)
		}
		if ownerID != memberID {
			return wrapWire(ErrPermissionDenied, "notification belongs to another member", nil)
		}
		if strings.HasPrefix(ref, "thr_") {
			_ = r.QueryRowContext(ctx,
				`SELECT visibility, title FROM thread WHERE id = ?`, ref,
			).Scan(&threadVis, &threadTitle)
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	locale = normalizeLocale(locale)
	// D2: NEVER return private thread title or message text in previews.
	if threadVis.Valid && threadVis.String == "private" {
		if locale == "en" {
			return PrivateTitleEN, nil
		}
		return PrivateTitleZhHans, nil
	}
	if threadTitle.Valid && strings.TrimSpace(threadTitle.String) != "" {
		return strings.TrimSpace(threadTitle.String), nil
	}
	if locale == "en" {
		return fmt.Sprintf("Guild Hall: %s", kind), nil
	}
	return fmt.Sprintf("百工坊：%s", kind), nil
}

func (s *Service) lookupThreadMeta(ctx context.Context, threadID string) (visibility, creatorID string, err error) {
	err = s.store.Read(ctx, func(r *store.Reader) error {
		var vis, creator sql.NullString
		qerr := r.QueryRowContext(ctx,
			`SELECT visibility, creator_id FROM thread WHERE id = ?`, threadID,
		).Scan(&vis, &creator)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("notify: lookup thread %s: %w", threadID, qerr)
		}
		visibility = vis.String
		creatorID = creator.String
		return nil
	})
	return visibility, creatorID, err
}

func (s *Service) recordNotificationRow(
	ctx context.Context,
	notifID, memberID, kind, ref, state string,
	heldUntil any,
) error {
	nowMs := s.now().UTC().UnixMilli()
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO notification (id, member_id, kind, ref, state, held_until, at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			notifID, memberID, kind, ref, state, heldUntil, nowMs,
		)
		if err != nil {
			return fmt.Errorf("notify: insert notification row: %w", err)
		}
		return nil
	})
}

func (s *Service) buildDeepLink(ev NotificationEvent) string {
	switch {
	case ev.AlertID != "":
		return AlertDeepLink(s.scheme, ev.AlertID)
	case ev.ThreadID != "":
		return ThreadDeepLink(s.scheme, ev.ThreadID, ev.Seq)
	case ev.HandoverID != "":
		return HandoverDeepLink(s.scheme, ev.HandoverID)
	case ev.BuildJobID != "":
		return BuildDeepLink(s.scheme, ev.BuildJobID)
	default:
		return s.scheme + "://home"
	}
}

func (s *Service) buildPushPayload(
	notifID string,
	ev NotificationEvent,
	locale, deepLink string,
	isPrivate, isCritical bool,
) PushPayload {
	p := PushPayload{
		NotificationID:  notifID,
		Kind:            ev.Kind,
		DeepLink:        deepLink,
		ThreadID:        ev.ThreadID,
		Seq:             ev.Seq,
		AlertID:         ev.AlertID,
		AlertKind:       ev.AlertKind,
		Severity:        ev.AlertSeverity,
		EscalationLevel: ev.EscalationLevel,
		Private:         isPrivate,
		Critical:        isCritical,
		CollapseID:      ev.CollapseID,
	}

	if ev.AlertID != "" || ev.Kind == EventAlertRouted {
		p.AndroidChannelID = "guildhall_alerts"
		if isCritical {
			p.InterruptionLevel = "critical"
		} else {
			p.InterruptionLevel = "time-sensitive"
		}
	} else {
		p.AndroidChannelID = "guildhall_messages"
		if isCritical {
			p.InterruptionLevel = "time-sensitive"
		} else {
			p.InterruptionLevel = "active"
		}
	}

	// D2 Private-thread lock-screen sanitization: strip body, excerpts, and thread title.
	if isPrivate {
		if locale == "en" {
			p.Title = PrivateTitleEN
		} else {
			p.Title = PrivateTitleZhHans
		}
		p.Subtitle = ""
		p.Body = ""
		return p
	}

	if locale == "en" {
		p.Title = firstNonEmpty(ev.TitleEN, ev.TitleZhHans, defaultEventTitle("en", ev.Kind))
		p.Body = firstNonEmpty(ev.BodyEN, ev.BodyZhHans)
	} else {
		p.Title = firstNonEmpty(ev.TitleZhHans, ev.TitleEN, defaultEventTitle("zh-Hans", ev.Kind))
		p.Body = firstNonEmpty(ev.BodyZhHans, ev.BodyEN)
	}
	return p
}

func defaultEventTitle(locale string, kind EventKind) string {
	if locale == "en" {
		switch kind {
		case EventTag:
			return "You were tagged in a thread"
		case EventMention:
			return "You were mentioned"
		case EventNeedsInput:
			return "Thread needs your input"
		case EventApprovalChanged:
			return "Approval status changed"
		case EventHandover:
			return "Handover checklist updated"
		case EventBuildFinished:
			return "Build finished"
		case EventBuildFailed:
			return "Build failed"
		case EventInterrupted:
			return "Thread was interrupted"
		case EventAlertRouted:
			return "On-duty alert"
		default:
			return "Guild Hall notification"
		}
	}
	switch kind {
	case EventTag:
		return "有人在会话中 @ 了你"
	case EventMention:
		return "有人提到了你"
	case EventNeedsInput:
		return "会话需要你的回复"
	case EventApprovalChanged:
		return "审批状态已更新"
	case EventHandover:
		return "交接清单有更新"
	case EventBuildFinished:
		return "构建已完成"
	case EventBuildFailed:
		return "构建失败"
	case EventInterrupted:
		return "会话已中断"
	case EventAlertRouted:
		return "值班告警"
	default:
		return "百工坊通知"
	}
}

func formatAlertBody(locale, severity, subject string, escalationLevel int32) string {
	subj := strings.TrimSpace(subject)
	if locale == "en" {
		prefix := "Warning"
		if severity == alerts.SeverityCritical {
			prefix = "Critical"
		}
		esc := ""
		switch escalationLevel {
		case alerts.EscalationBackup:
			esc = " (escalated to backup)"
		case alerts.EscalationAllAdmins:
			esc = " (escalated to all admins)"
		}
		if subj != "" {
			return fmt.Sprintf("%s alert on %s%s. Tap to open P18.", prefix, subj, esc)
		}
		return fmt.Sprintf("%s alert%s. Tap to open P18.", prefix, esc)
	}
	prefix := "警告"
	if severity == alerts.SeverityCritical {
		prefix = "严重"
	}
	esc := ""
	switch escalationLevel {
	case alerts.EscalationBackup:
		esc = "（已升级至备班）"
	case alerts.EscalationAllAdmins:
		esc = "（已升级至全部管理员）"
	}
	if subj != "" {
		return fmt.Sprintf("%s告警：%s%s。点击打开 P18。", prefix, subj, esc)
	}
	return fmt.Sprintf("%s告警%s。点击打开 P18。", prefix, esc)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
