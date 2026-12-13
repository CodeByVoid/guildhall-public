package privacy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Compile-time interface check: *Service directly satisfies api.PrivacyChecker.
var _ api.PrivacyChecker = (*Service)(nil)

// Service owns versioned privacy notices (`privacy_notice`), member acknowledgements
// (`privacy_ack`), in-memory privacy-gate caching, dynamic "What is recorded" card data,
// and Feishu bot privacy gate cards (WP-185, R38).
type Service struct {
	store       *store.Store
	settings    *settings.Registry
	audit       TxAuditSink
	pub         Publisher
	perms       PermissionChecker
	roleChecker RoleChecker
	roles       RoleResolver
	verifier    TokenVerifier
	onDuty      OnDutyResolver
	owner       OwnerResolver
	deepLinks   feishu.DeepLinkConfig
	now         func() time.Time
	logger      *slog.Logger

	cacheMu              sync.RWMutex
	cacheLoaded          bool
	cachedCurrentVersion int32
	ackedByMember        map[string]int32
}

// New creates a privacy Service backed by SQLite store st and optional collaborators in opts.
// It primes the in-memory privacy-gate cache from SQLite on startup.
func New(st *store.Store, opts Options) (*Service, error) {
	if st == nil {
		return nil, errors.New("privacy: store is required")
	}
	auditSink := opts.Audit
	if auditSink == nil && opts.AuditLog != nil {
		auditSink = NewAuditLogAdapter(opts.AuditLog)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	s := &Service{
		store:         st,
		settings:      opts.Settings,
		audit:         auditSink,
		pub:           opts.Publisher,
		perms:         opts.Permissions,
		roleChecker:   opts.RoleChecker,
		roles:         opts.Roles,
		verifier:      opts.Verifier,
		onDuty:        opts.OnDuty,
		owner:         opts.Owner,
		deepLinks:     opts.DeepLinks,
		now:           nowFn,
		logger:        logger,
		ackedByMember: make(map[string]int32),
	}

	if err := s.primeCache(context.Background()); err != nil {
		return nil, fmt.Errorf("privacy: prime cache: %w", err)
	}
	return s, nil
}

// primeCache loads the current notice version and per-member max ack versions from SQLite.
func (s *Service) primeCache(ctx context.Context) error {
	var curVer int32
	acks := make(map[string]int32)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(version), 0) FROM privacy_notice WHERE published_at > 0`,
		).Scan(&curVer); err != nil {
			return err
		}
		rows, err := r.QueryContext(ctx,
			`SELECT member_id, COALESCE(MAX(version), 0) FROM privacy_ack GROUP BY member_id`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var memberID string
			var ver int32
			if err := rows.Scan(&memberID, &ver); err != nil {
				return err
			}
			acks[memberID] = ver
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}

	s.cacheMu.Lock()
	s.cachedCurrentVersion = curVer
	s.ackedByMember = acks
	s.cacheLoaded = true
	s.cacheMu.Unlock()
	return nil
}

// InvalidateCache clears the in-memory privacy-gate cache so the next check reloads from SQLite.
// Useful when an external `privacy.notice_published` event or direct DB update occurs (Dev Plan §3.4).
func (s *Service) InvalidateCache() {
	s.cacheMu.Lock()
	s.cacheLoaded = false
	s.cachedCurrentVersion = 0
	clear(s.ackedByMember)
	s.cacheMu.Unlock()
}

// EnsureDefaultNotice idempotently seeds privacy_notice version 1 on first hub start if the table
// is empty, storing the exact WP-185 step 5 bilingual EN and zh-Hans templates (with `{days}`
// placeholder rendered dynamically from `privacy.prompt_retention_days` on read).
// `published_by` is set to ownerID, or the `hub_owner` member if ownerID is empty, or `"system"`
// when no owner has been initialized yet.
// Returns the version 1 notice (live-rendered), whether it was newly seeded, and any error.
func (s *Service) EnsureDefaultNotice(ctx context.Context, ownerID string) (Notice, bool, error) {
	nowMs := s.now().UTC().UnixMilli()
	if nowMs <= 0 {
		nowMs = 1
	}

	var (
		raw    Notice
		seeded bool
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var existing Notice
		qerr := w.QueryRowContext(ctx,
			`SELECT version, text_en, text_zh, published_at, published_by
			   FROM privacy_notice
			  ORDER BY version ASC
			  LIMIT 1`,
		).Scan(&existing.Version, &existing.TemplateTextEN, &existing.TemplateTextZH, &existing.PublishedAt, &existing.PublishedByID)
		switch {
		case qerr == nil:
			raw = existing
			seeded = false
			return nil
		case !errors.Is(qerr, sql.ErrNoRows):
			return fmt.Errorf("privacy: check existing notices: %w", qerr)
		}

		pubBy := strings.TrimSpace(ownerID)
		if pubBy == "" {
			var dbOwner string
			oerr := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&dbOwner)
			if oerr == nil && strings.TrimSpace(dbOwner) != "" {
				pubBy = strings.TrimSpace(dbOwner)
			}
		}
		if pubBy == "" {
			pubBy = "system"
		}

		if _, err := w.ExecContext(ctx,
			`INSERT INTO privacy_notice (version, text_en, text_zh, published_at, published_by)
			 VALUES (1, ?, ?, ?, ?)`,
			DefaultNoticeV1TextEN, DefaultNoticeV1TextZH, nowMs, pubBy,
		); err != nil {
			return fmt.Errorf("privacy: seed default notice v1: %w", err)
		}

		if s.audit != nil {
			if err := s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  pubBy,
				Action: AuditActionNoticePublished,
				Target: "v1",
				Details: map[string]any{
					"version": 1,
					"seeded":  true,
				},
			}); err != nil {
				return fmt.Errorf("privacy: audit seeded notice v1: %w", err)
			}
		}

		raw = Notice{
			Version:        1,
			TemplateTextEN: DefaultNoticeV1TextEN,
			TemplateTextZH: DefaultNoticeV1TextZH,
			PublishedAt:    nowMs,
			PublishedByID:  pubBy,
		}
		seeded = true

		w.AfterCommit(func() {
			s.cacheMu.Lock()
			if s.cachedCurrentVersion < 1 {
				s.cachedCurrentVersion = 1
			}
			s.cacheLoaded = true
			s.cacheMu.Unlock()
		})
		return nil
	})
	if err != nil {
		return Notice{}, false, err
	}

	snap := s.loadSettingsSnapshot(ctx, "")
	raw.PublishedByName = s.lookupMemberName(ctx, raw.PublishedByID)
	raw.TextEN = RenderNoticeText(raw.TemplateTextEN, snap.PromptRetentionDays)
	raw.TextZH = RenderNoticeText(raw.TemplateTextZH, snap.PromptRetentionDays)
	return raw, seeded, nil
}

// NeedsPrivacyAck implements api.PrivacyChecker (Dev Plan §2.2 step 8, R38, ADR 0013).
// Returns true when a published privacy notice exists and memberID has not acknowledged the latest version.
func (s *Service) NeedsPrivacyAck(ctx context.Context, memberID string) (bool, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return false, nil
	}

	// Fast path: check in-memory cache.
	s.cacheMu.RLock()
	loaded := s.cacheLoaded
	cur := s.cachedCurrentVersion
	acked, known := s.ackedByMember[memberID]
	s.cacheMu.RUnlock()

	if loaded && (cur == 0 || known) {
		return cur > 0 && acked < cur, nil
	}

	// Slow path: read from SQLite without holding cacheMu, then merge monotonically.
	var dbCur, dbAcked int32
	err := s.store.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(version), 0) FROM privacy_notice WHERE published_at > 0`,
		).Scan(&dbCur); err != nil {
			return err
		}
		if err := r.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(version), 0) FROM privacy_ack WHERE member_id = ?`,
			memberID,
		).Scan(&dbAcked); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("privacy: check ack state for %s: %w", memberID, err)
	}

	s.cacheMu.Lock()
	if !s.cacheLoaded {
		s.cachedCurrentVersion = dbCur
		s.cacheLoaded = true
	} else if dbCur > s.cachedCurrentVersion {
		s.cachedCurrentVersion = dbCur
	}
	if prev, ok := s.ackedByMember[memberID]; !ok || dbAcked > prev {
		s.ackedByMember[memberID] = dbAcked
	}
	finalCur := s.cachedCurrentVersion
	finalAcked := s.ackedByMember[memberID]
	s.cacheMu.Unlock()

	return finalCur > 0 && finalAcked < finalCur, nil
}

// NeedsAck is an alias of NeedsPrivacyAck matching Dev Plan §3.4 `privacy`.
func (s *Service) NeedsAck(ctx context.Context, memberID string) (bool, error) {
	return s.NeedsPrivacyAck(ctx, memberID)
}

// HasAckedCurrent reports whether memberID satisfies the current published privacy notice
// (complement of NeedsPrivacyAck; returns true if no notice has been published yet).
func (s *Service) HasAckedCurrent(ctx context.Context, memberID string) (bool, error) {
	needs, err := s.NeedsPrivacyAck(ctx, memberID)
	if err != nil {
		return false, err
	}
	return !needs, nil
}

// PrivacyState returns the current published notice version, memberID's highest acknowledged
// version, and whether acknowledgement is required.
func (s *Service) PrivacyState(ctx context.Context, memberID string) (State, error) {
	memberID = strings.TrimSpace(memberID)
	var cur, acked int32
	err := s.store.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(version), 0) FROM privacy_notice WHERE published_at > 0`,
		).Scan(&cur); err != nil {
			return err
		}
		if memberID != "" {
			if err := r.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(version), 0) FROM privacy_ack WHERE member_id = ?`,
				memberID,
			).Scan(&acked); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return State{}, fmt.Errorf("privacy: read state: %w", err)
	}
	return State{
		CurrentVersion: cur,
		AckedVersion:   acked,
		NeedsAck:       cur > 0 && acked < cur,
	}, nil
}

// GetPrivacyNotice returns the current latest privacy notice version (both template and live-rendered
// with `privacy.prompt_retention_days`), the member's ack state, live settings snapshot, contact admin
// attribution (on-duty primary or hub owner), and the structured "What is recorded / never recorded" card.
func (s *Service) GetPrivacyNotice(ctx context.Context, memberID string) (NoticeView, error) {
	return s.getNotice(ctx, memberID, nil)
}

// GetPrivacyNoticeVersion returns a specific published privacy notice version (or the latest when
// version <= 0) along with the caller's ack state, live settings, contact admin, and card payload.
func (s *Service) GetPrivacyNoticeVersion(ctx context.Context, memberID string, version int32) (NoticeView, error) {
	if version <= 0 {
		return s.getNotice(ctx, memberID, nil)
	}
	v := version
	return s.getNotice(ctx, memberID, &v)
}

func (s *Service) getNotice(ctx context.Context, memberID string, requestedVersion *int32) (NoticeView, error) {
	memberID = strings.TrimSpace(memberID)
	var (
		notice     Notice
		currentVer int32
		ackedVer   int32
		ackedAt    sql.NullInt64
	)

	err := s.store.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(version), 0) FROM privacy_notice WHERE published_at > 0`,
		).Scan(&currentVer); err != nil {
			return err
		}

		var qerr error
		if requestedVersion != nil {
			qerr = r.QueryRowContext(ctx,
				`SELECT version, text_en, text_zh, published_at, published_by
				   FROM privacy_notice
				  WHERE version = ?`,
				*requestedVersion,
			).Scan(&notice.Version, &notice.TemplateTextEN, &notice.TemplateTextZH, &notice.PublishedAt, &notice.PublishedByID)
		} else {
			qerr = r.QueryRowContext(ctx,
				`SELECT version, text_en, text_zh, published_at, published_by
				   FROM privacy_notice
				  ORDER BY version DESC
				  LIMIT 1`,
			).Scan(&notice.Version, &notice.TemplateTextEN, &notice.TemplateTextZH, &notice.PublishedAt, &notice.PublishedByID)
		}
		if errors.Is(qerr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if qerr != nil {
			return qerr
		}

		if memberID != "" {
			if err := r.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(version), 0) FROM privacy_ack WHERE member_id = ?`,
				memberID,
			).Scan(&ackedVer); err != nil {
				return err
			}
			aerr := r.QueryRowContext(ctx,
				`SELECT acked_at FROM privacy_ack WHERE member_id = ? AND version = ?`,
				memberID, notice.Version,
			).Scan(&ackedAt)
			if aerr != nil && !errors.Is(aerr, sql.ErrNoRows) {
				return aerr
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return NoticeView{}, newError(ErrNotFound, "privacy notice not found", nil)
		}
		return NoticeView{}, fmt.Errorf("privacy: get notice: %w", err)
	}

	snap := s.loadSettingsSnapshot(ctx, memberID)
	contact := s.resolveContactAdmin(ctx)
	notice.PublishedByName = s.lookupMemberName(ctx, notice.PublishedByID)
	notice.TextEN = RenderNoticeText(notice.TemplateTextEN, snap.PromptRetentionDays)
	notice.TextZH = RenderNoticeText(notice.TemplateTextZH, snap.PromptRetentionDays)

	var ackedAtPtr *int64
	if ackedAt.Valid {
		ts := ackedAt.Int64
		ackedAtPtr = &ts
	}

	card := GenerateWhatIsRecordedCard(notice.Version, ackedVer, ackedAtPtr, snap, contact)

	return NoticeView{
		Notice:         notice,
		CurrentVersion: currentVer,
		AckedVersion:   ackedVer,
		AckedAt:        ackedAtPtr,
		AckRequired:    currentVer > 0 && ackedVer < currentVer,
		Settings:       snap,
		ContactAdmin:   contact,
		Card:           card,
	}, nil
}

// AckPrivacyNotice records a member's acknowledgement of the current privacy notice version in
// `privacy_ack`, writes one atomic hash-chained `privacy.acked` audit row, updates the in-memory
// privacy-gate cache immediately, and broadcasts `privacy.acked` on `me:<member_id>` and `hub`.
//
// Calling AckPrivacyNotice again for a version the member has already acknowledged is idempotent:
// it returns the existing acknowledgement timestamp without overwriting the row or writing a
// duplicate `privacy.acked` audit row.
func (s *Service) AckPrivacyNotice(ctx context.Context, in AckInput) (AckResult, error) {
	memberID := strings.TrimSpace(in.MemberID)
	if memberID == "" {
		return AckResult{}, newError(ErrUnauthenticated, "member_id is required", nil)
	}
	if in.Version <= 0 {
		return AckResult{}, invalidArgError("version must be positive", FieldError{
			Field:   "version",
			Reason:  "invalid_version",
			Message: "privacy notice version must be >= 1",
		})
	}
	client := strings.TrimSpace(in.Client)
	if client == "" {
		client = "unknown"
	}
	deviceID := strings.TrimSpace(in.DeviceID)
	nowMs := s.now().UTC().UnixMilli()

	var (
		res       AckResult
		shouldPub bool
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var curVer int32
		if err := w.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(version), 0) FROM privacy_notice WHERE published_at > 0`,
		).Scan(&curVer); err != nil {
			return fmt.Errorf("privacy: read current notice version: %w", err)
		}
		if curVer == 0 {
			return newError(ErrNotFound, "no privacy notice has been published", nil)
		}
		if in.Version != curVer {
			return invalidArgError(
				fmt.Sprintf("must acknowledge current privacy notice version %d (got %d)", curVer, in.Version),
				FieldError{
					Field:   "version",
					Reason:  "stale_version",
					Message: fmt.Sprintf("version must equal current version %d", curVer),
				},
			)
		}

		// Ensure the member exists so missing members return canonical not_found rather than raw FK error.
		var exists int
		if err := w.QueryRowContext(ctx, `SELECT 1 FROM member WHERE id = ?`, memberID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return newError(ErrNotFound, fmt.Sprintf("member %s not found", memberID), nil)
			}
			return fmt.Errorf("privacy: verify member %s: %w", memberID, err)
		}

		// Idempotency check: if already acknowledged for this version, return existing record with no extra audit row.
		var (
			existingAt     int64
			existingClient string
			existingDev    sql.NullString
		)
		qerr := w.QueryRowContext(ctx,
			`SELECT acked_at, client, device_id FROM privacy_ack WHERE member_id = ? AND version = ?`,
			memberID, curVer,
		).Scan(&existingAt, &existingClient, &existingDev)
		switch {
		case qerr == nil:
			res = AckResult{
				Version:      curVer,
				AckedAt:      existingAt,
				Client:       existingClient,
				DeviceID:     existingDev.String,
				AlreadyAcked: true,
				State: State{
					CurrentVersion: curVer,
					AckedVersion:   curVer,
					NeedsAck:       false,
				},
			}
			w.AfterCommit(func() {
				s.cacheRecordAck(memberID, curVer, curVer)
			})
			return nil
		case !errors.Is(qerr, sql.ErrNoRows):
			return fmt.Errorf("privacy: check existing ack: %w", qerr)
		}

		var devArg any
		if deviceID != "" {
			devArg = deviceID
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO privacy_ack (member_id, version, acked_at, client, device_id)
			 VALUES (?, ?, ?, ?, ?)`,
			memberID, curVer, nowMs, client, devArg,
		); err != nil {
			return fmt.Errorf("privacy: insert privacy_ack: %w", err)
		}

		if s.audit != nil {
			if err := s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  memberID,
				Action: AuditActionAcked,
				Target: fmt.Sprintf("v%d", curVer),
				Details: map[string]any{
					"version":   int(curVer),
					"client":    client,
					"device_id": deviceID,
				},
			}); err != nil {
				return fmt.Errorf("privacy: audit privacy.acked: %w", err)
			}
		}

		res = AckResult{
			Version:      curVer,
			AckedAt:      nowMs,
			Client:       client,
			DeviceID:     deviceID,
			AlreadyAcked: false,
			State: State{
				CurrentVersion: curVer,
				AckedVersion:   curVer,
				NeedsAck:       false,
			},
		}
		shouldPub = true

		w.AfterCommit(func() {
			s.cacheRecordAck(memberID, curVer, curVer)
		})
		return nil
	})
	if err != nil {
		return AckResult{}, err
	}

	if shouldPub && s.pub != nil {
		payload := &v1.PrivacyAcked{
			MemberId: memberID,
			Version:  res.Version,
			Client:   res.Client,
			DeviceId: res.DeviceID,
		}
		// Notify member's other connected devices (Dev Plan §18.5) and P19 admin subscribers on `hub`.
		if perr := s.pub.Publish(ctx, "me:"+memberID, EventAcked, payload); perr != nil {
			s.logger.Warn("privacy: failed to publish privacy.acked on me topic",
				"member_id", memberID, "version", res.Version, "error", perr)
		}
		if perr := s.pub.Publish(ctx, "hub", EventAcked, payload); perr != nil {
			s.logger.Warn("privacy: failed to publish privacy.acked on hub topic",
				"member_id", memberID, "version", res.Version, "error", perr)
		}
	}

	return res, nil
}

// PublishPrivacyNotice publishes a new privacy notice version (`version = last + 1`).
// Requires `admin` or `super_admin`, requires both `text_en` and `text_zh` (200 to 20,000 runes),
// enforces optimistic `based_on_version` when > 0 (`aborted/version_conflict`), writes an atomic
// `privacy.notice_published` audit row, immediately updates the in-memory gate cache so all members
// must re-acknowledge, preserves all historical versions and previous acknowledgements untouched,
// and publishes `privacy.notice_published` on topic `hub` and each active member's `me:<id>` topic.
func (s *Service) PublishPrivacyNotice(ctx context.Context, in PublishInput) (PublishResult, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return PublishResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if err := s.requirePublishPermission(ctx, actorID); err != nil {
		return PublishResult{}, err
	}

	textEN := strings.TrimSpace(in.TextEN)
	textZH := strings.TrimSpace(in.TextZH)
	if err := validateNoticeTexts(textEN, textZH); err != nil {
		return PublishResult{}, err
	}
	if in.BasedOnVersion < 0 {
		return PublishResult{}, invalidArgError("based_on_version cannot be negative", FieldError{
			Field:   "based_on_version",
			Reason:  "invalid_version",
			Message: "based_on_version must be >= 0",
		})
	}

	nowMs := s.now().UTC().UnixMilli()
	if nowMs <= 0 {
		nowMs = 1
	}

	var (
		published     Notice
		activeMembers []string
	)

	snap := s.loadSettingsSnapshot(ctx, "")

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var (
			cur    Notice
			hasCur bool
		)
		qerr := w.QueryRowContext(ctx,
			`SELECT version, text_en, text_zh, published_at, published_by
			   FROM privacy_notice
			  ORDER BY version DESC
			  LIMIT 1`,
		).Scan(&cur.Version, &cur.TemplateTextEN, &cur.TemplateTextZH, &cur.PublishedAt, &cur.PublishedByID)
		switch {
		case qerr == nil:
			hasCur = true
		case errors.Is(qerr, sql.ErrNoRows):
			hasCur = false
		default:
			return fmt.Errorf("privacy: read latest notice: %w", qerr)
		}

		if in.BasedOnVersion > 0 && in.BasedOnVersion != cur.Version {
			if hasCur {
				var pubName string
				if nerr := w.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, cur.PublishedByID).Scan(&pubName); nerr == nil && strings.TrimSpace(pubName) != "" {
					cur.PublishedByName = strings.TrimSpace(pubName)
				}
				cur.TextEN = RenderNoticeText(cur.TemplateTextEN, snap.PromptRetentionDays)
				cur.TextZH = RenderNoticeText(cur.TemplateTextZH, snap.PromptRetentionDays)
				return versionConflictError(cur)
			}
			return newError(ErrVersionConflict, fmt.Sprintf("based_on_version %d does not match current version 0", in.BasedOnVersion), nil)
		}

		nextVer := cur.Version + 1
		if _, err := w.ExecContext(ctx,
			`INSERT INTO privacy_notice (version, text_en, text_zh, published_at, published_by)
			 VALUES (?, ?, ?, ?, ?)`,
			nextVer, textEN, textZH, nowMs, actorID,
		); err != nil {
			return fmt.Errorf("privacy: insert notice v%d: %w", nextVer, err)
		}

		if s.audit != nil {
			if err := s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  actorID,
				Action: AuditActionNoticePublished,
				Target: fmt.Sprintf("v%d", nextVer),
				Details: map[string]any{
					"version":          int(nextVer),
					"based_on_version": int(in.BasedOnVersion),
					"text_en_chars":    utf8.RuneCountInString(textEN),
					"text_zh_chars":    utf8.RuneCountInString(textZH),
				},
			}); err != nil {
				return fmt.Errorf("privacy: audit privacy.notice_published: %w", err)
			}
		}

		// Snapshot active members so connected clients receive `privacy.notice_published` on `me:<id>`.
		rows, err := w.QueryContext(ctx, `SELECT id FROM member WHERE status = 'active'`)
		if err == nil {
			for rows.Next() {
				var id string
				if scanErr := rows.Scan(&id); scanErr == nil && id != "" {
					activeMembers = append(activeMembers, id)
				}
			}
			_ = rows.Close()
		}

		published = Notice{
			Version:        nextVer,
			TemplateTextEN: textEN,
			TemplateTextZH: textZH,
			PublishedAt:    nowMs,
			PublishedByID:  actorID,
		}

		w.AfterCommit(func() {
			s.cacheMu.Lock()
			if nextVer > s.cachedCurrentVersion {
				s.cachedCurrentVersion = nextVer
			}
			s.cacheLoaded = true
			s.cacheMu.Unlock()
		})
		return nil
	})
	if err != nil {
		return PublishResult{}, err
	}

	published.PublishedByName = s.lookupMemberName(ctx, published.PublishedByID)
	published.TextEN = RenderNoticeText(published.TemplateTextEN, snap.PromptRetentionDays)
	published.TextZH = RenderNoticeText(published.TemplateTextZH, snap.PromptRetentionDays)

	if s.pub != nil {
		payload := &v1.PrivacyNoticePublished{Version: published.Version}
		if perr := s.pub.Publish(ctx, "hub", EventNoticePublished, payload); perr != nil {
			s.logger.Warn("privacy: failed to publish privacy.notice_published on hub topic",
				"version", published.Version, "error", perr)
		}
		for _, mid := range activeMembers {
			if perr := s.pub.Publish(ctx, "me:"+mid, EventNoticePublished, payload); perr != nil {
				s.logger.Warn("privacy: failed to publish privacy.notice_published on me topic",
					"member_id", mid, "version", published.Version, "error", perr)
			}
		}
	}

	return PublishResult{Notice: published}, nil
}

// ListPrivacyNoticeVersions returns all published privacy notice versions in descending version
// order, with rendered bilingual texts, acknowledgement counts, recorded acknowledgements, and
// the list of active members who have not yet acknowledged each version (Master Plan 16.3, P19).
func (s *Service) ListPrivacyNoticeVersions(ctx context.Context) ([]NoticeVersionSummary, error) {
	var (
		notices       []Notice
		activeMembers []MemberRef
		acksByVersion = make(map[int32][]AckRecord)
		memberNames   = make(map[string]string)
	)

	err := s.store.Read(ctx, func(r *store.Reader) error {
		// Load all member names for attribution.
		mRows, err := r.QueryContext(ctx, `SELECT id, name, status FROM member ORDER BY name ASC, id ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = mRows.Close() }()
		for mRows.Next() {
			var id, name, status string
			if err := mRows.Scan(&id, &name, &status); err != nil {
				return err
			}
			memberNames[id] = name
			if status == "active" {
				activeMembers = append(activeMembers, MemberRef{MemberID: id, Name: name})
			}
		}
		if err := mRows.Err(); err != nil {
			return err
		}

		// Load all notice versions newest first.
		nRows, err := r.QueryContext(ctx,
			`SELECT version, text_en, text_zh, published_at, published_by
			   FROM privacy_notice
			  ORDER BY version DESC`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = nRows.Close() }()
		for nRows.Next() {
			var n Notice
			if err := nRows.Scan(&n.Version, &n.TemplateTextEN, &n.TemplateTextZH, &n.PublishedAt, &n.PublishedByID); err != nil {
				return err
			}
			notices = append(notices, n)
		}
		if err := nRows.Err(); err != nil {
			return err
		}

		// Load all acknowledgements across all versions.
		aRows, err := r.QueryContext(ctx,
			`SELECT member_id, version, acked_at, client, COALESCE(device_id, '')
			   FROM privacy_ack
			  ORDER BY version DESC, acked_at ASC, member_id ASC`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = aRows.Close() }()
		for aRows.Next() {
			var rec AckRecord
			if err := aRows.Scan(&rec.MemberID, &rec.Version, &rec.AckedAt, &rec.Client, &rec.DeviceID); err != nil {
				return err
			}
			rec.MemberName = memberNames[rec.MemberID]
			acksByVersion[rec.Version] = append(acksByVersion[rec.Version], rec)
		}
		return aRows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("privacy: list notice versions: %w", err)
	}

	snap := s.loadSettingsSnapshot(ctx, "")
	out := make([]NoticeVersionSummary, 0, len(notices))
	for _, n := range notices {
		n.PublishedByName = memberNames[n.PublishedByID]
		if n.PublishedByName == "" {
			n.PublishedByName = n.PublishedByID
		}
		n.TextEN = RenderNoticeText(n.TemplateTextEN, snap.PromptRetentionDays)
		n.TextZH = RenderNoticeText(n.TemplateTextZH, snap.PromptRetentionDays)

		acks := acksByVersion[n.Version]
		ackedSet := make(map[string]struct{}, len(acks))
		for _, a := range acks {
			ackedSet[a.MemberID] = struct{}{}
		}
		unacked := make([]MemberRef, 0)
		activeAcked := 0
		for _, m := range activeMembers {
			if _, ok := ackedSet[m.MemberID]; ok {
				activeAcked++
			} else {
				unacked = append(unacked, m)
			}
		}

		out = append(out, NoticeVersionSummary{
			Notice:            n,
			AckedCount:        len(acks),
			ActiveAckedCount:  activeAcked,
			ActiveMemberCount: len(activeMembers),
			UnackedMembers:    unacked,
			Acks:              acks,
		})
	}
	return out, nil
}

// ListVersionAcks returns all recorded acknowledgements for a specific notice version.
func (s *Service) ListVersionAcks(ctx context.Context, version int32) ([]AckRecord, error) {
	if version <= 0 {
		return nil, invalidArgError("version must be positive", FieldError{
			Field:   "version",
			Reason:  "invalid_version",
			Message: "version must be >= 1",
		})
	}
	var out []AckRecord
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx,
			`SELECT pa.member_id, COALESCE(m.name, ''), pa.version, pa.acked_at, pa.client, COALESCE(pa.device_id, '')
			   FROM privacy_ack pa
			   LEFT JOIN member m ON m.id = pa.member_id
			  WHERE pa.version = ?
			  ORDER BY pa.acked_at ASC, pa.member_id ASC`,
			version,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var rec AckRecord
			if err := rows.Scan(&rec.MemberID, &rec.MemberName, &rec.Version, &rec.AckedAt, &rec.Client, &rec.DeviceID); err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("privacy: list acks for v%d: %w", version, err)
	}
	return out, nil
}

// BuildWhatIsRecordedCard constructs the dynamic "What is recorded / never recorded" card payload
// for memberID from the current notice version, live internal/settings values, and contact admin.
func (s *Service) BuildWhatIsRecordedCard(ctx context.Context, memberID string) (WhatIsRecordedCard, error) {
	memberID = strings.TrimSpace(memberID)
	var (
		curVer   int32
		ackedVer int32
		ackedAt  sql.NullInt64
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(version), 0) FROM privacy_notice WHERE published_at > 0`,
		).Scan(&curVer); err != nil {
			return err
		}
		if memberID != "" {
			if err := r.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(version), 0) FROM privacy_ack WHERE member_id = ?`,
				memberID,
			).Scan(&ackedVer); err != nil {
				return err
			}
			if curVer > 0 {
				aerr := r.QueryRowContext(ctx,
					`SELECT acked_at FROM privacy_ack WHERE member_id = ? AND version = ?`,
					memberID, curVer,
				).Scan(&ackedAt)
				if aerr != nil && !errors.Is(aerr, sql.ErrNoRows) {
					return aerr
				}
			}
		}
		return nil
	})
	if err != nil {
		return WhatIsRecordedCard{}, fmt.Errorf("privacy: build card: %w", err)
	}

	var ackedAtPtr *int64
	if ackedAt.Valid {
		ts := ackedAt.Int64
		ackedAtPtr = &ts
	}
	snap := s.loadSettingsSnapshot(ctx, memberID)
	contact := s.resolveContactAdmin(ctx)
	return GenerateWhatIsRecordedCard(curVer, ackedVer, ackedAtPtr, snap, contact), nil
}

func (s *Service) cacheRecordAck(memberID string, currentVersion, ackedVersion int32) {
	s.cacheMu.Lock()
	if currentVersion > s.cachedCurrentVersion {
		s.cachedCurrentVersion = currentVersion
	}
	if prev, ok := s.ackedByMember[memberID]; !ok || ackedVersion > prev {
		s.ackedByMember[memberID] = ackedVersion
	}
	s.cacheLoaded = true
	s.cacheMu.Unlock()
}

func (s *Service) requirePublishPermission(ctx context.Context, actorID string) error {
	if s.perms != nil {
		ok, err := s.perms.Allow(ctx, actorID, PermissionPrivacyPublish, identity.ScopeAll)
		if err != nil {
			return fmt.Errorf("privacy: check permission %s: %w", PermissionPrivacyPublish, err)
		}
		if !ok {
			return newError(ErrRoleDenied, "only admin or super_admin can publish a privacy notice", nil)
		}
		return nil
	}
	if s.roleChecker != nil {
		ok, err := s.roleChecker.HasRole(ctx, actorID, identity.RoleAdmin, identity.ScopeAll)
		if err != nil {
			return fmt.Errorf("privacy: check admin role: %w", err)
		}
		if !ok {
			return newError(ErrRoleDenied, "only admin or super_admin can publish a privacy notice", nil)
		}
		return nil
	}
	if s.roles != nil {
		grants, err := s.roles.RolesOf(ctx, actorID)
		if err != nil {
			return fmt.Errorf("privacy: load roles for %s: %w", actorID, err)
		}
		for _, g := range grants {
			scope := g.Scope
			if scope == "" {
				scope = identity.ScopeAll
			}
			if scope != identity.ScopeAll {
				continue
			}
			if g.Role == identity.RoleAdmin || g.Role == identity.RoleSuperAdmin {
				return nil
			}
		}
		return newError(ErrRoleDenied, "only admin or super_admin can publish a privacy notice", nil)
	}
	// Fail closed when no authorization port is wired.
	return newError(ErrRoleDenied, "only admin or super_admin can publish a privacy notice", nil)
}

func validateNoticeTexts(textEN, textZH string) error {
	var fields []FieldError
	enRunes := utf8.RuneCountInString(textEN)
	zhRunes := utf8.RuneCountInString(textZH)

	switch {
	case enRunes == 0:
		fields = append(fields, FieldError{
			Field:   "text_en",
			Reason:  "required",
			Message: "English notice text is required",
		})
	case enRunes < MinNoticeTextRunes:
		fields = append(fields, FieldError{
			Field:   "text_en",
			Reason:  "too_short",
			Message: fmt.Sprintf("English notice text must be at least %d characters (got %d)", MinNoticeTextRunes, enRunes),
		})
	case enRunes > MaxNoticeTextRunes:
		fields = append(fields, FieldError{
			Field:   "text_en",
			Reason:  "too_long",
			Message: fmt.Sprintf("English notice text must be at most %d characters (got %d)", MaxNoticeTextRunes, enRunes),
		})
	}

	switch {
	case zhRunes == 0:
		fields = append(fields, FieldError{
			Field:   "text_zh",
			Reason:  "required",
			Message: "Simplified Chinese (zh-Hans) notice text is required",
		})
	case zhRunes < MinNoticeTextRunes:
		fields = append(fields, FieldError{
			Field:   "text_zh",
			Reason:  "too_short",
			Message: fmt.Sprintf("Simplified Chinese (zh-Hans) notice text must be at least %d characters (got %d)", MinNoticeTextRunes, zhRunes),
		})
	case zhRunes > MaxNoticeTextRunes:
		fields = append(fields, FieldError{
			Field:   "text_zh",
			Reason:  "too_long",
			Message: fmt.Sprintf("Simplified Chinese (zh-Hans) notice text must be at most %d characters (got %d)", MaxNoticeTextRunes, zhRunes),
		})
	}

	if len(fields) > 0 {
		return invalidArgError("both English and zh-Hans privacy notice texts are required (200 to 20,000 characters)", fields...)
	}
	return nil
}

// loadSettingsSnapshot reads live privacy and diagnostics settings strictly through internal/settings
// (Dev Plan §1: never queries `hub_setting` directly). Falls back to spec defaults if registry is nil.
func (s *Service) loadSettingsSnapshot(ctx context.Context, memberID string) SettingsSnapshot {
	snap := SettingsSnapshot{
		ActiveTimeEnabled:        true,
		PromptRetentionDays:      DefaultPromptRetentionDays,
		CrashReportsEnabled:      true,
		DiagnosticsRetentionDays: DefaultDiagnosticsRetentionDays,
		MemberCrashReports:       true,
		EffectiveCrashReports:    true,
	}
	if s.settings == nil {
		return snap
	}

	if active, err := settings.Get[bool](ctx, s.settings, settings.KeyActiveTimeEnabled); err == nil {
		snap.ActiveTimeEnabled = active
	} else {
		s.logger.Warn("privacy: failed to read privacy.active_time.enabled", "error", err)
	}
	if days, err := settings.Get[int](ctx, s.settings, settings.KeyPromptRetentionDays); err == nil && days > 0 {
		snap.PromptRetentionDays = days
	} else if err != nil {
		s.logger.Warn("privacy: failed to read privacy.prompt_retention_days", "error", err)
	}
	if crash, err := settings.Get[bool](ctx, s.settings, settings.KeyCrashReportsEnabled); err == nil {
		snap.CrashReportsEnabled = crash
	} else {
		s.logger.Warn("privacy: failed to read diagnostics.crash_reports.enabled", "error", err)
	}
	if diagDays, err := settings.Get[int](ctx, s.settings, settings.KeyDiagnosticsRetentionDays); err == nil && diagDays > 0 {
		snap.DiagnosticsRetentionDays = diagDays
	} else if err != nil {
		s.logger.Warn("privacy: failed to read diagnostics.retention_days", "error", err)
	}
	if memberID != "" {
		if entry, err := s.settings.GetMember(ctx, memberID, settings.KeyMeCrashReports); err == nil {
			snap.MemberCrashReports = strings.TrimSpace(entry.ValueJSON) == "true"
		}
	}
	snap.EffectiveCrashReports = snap.CrashReportsEnabled && snap.MemberCrashReports
	return snap
}

// resolveContactAdmin determines who is named in "Questions? Contact {admin}" (WP-185 step 4):
// current on-duty primary if configured and active, otherwise the hub owner, otherwise "Admin".
func (s *Service) resolveContactAdmin(ctx context.Context) ContactAdmin {
	// 1. Current on-duty primary via injected OnDutyResolver port or SQLite on_duty_slot fallback.
	if s.onDuty != nil {
		if ref, ok, err := s.onDuty.PrimaryOnDuty(ctx); err == nil && ok && strings.TrimSpace(ref.Name) != "" {
			return ContactAdmin{
				MemberID: ref.MemberID,
				Name:     strings.TrimSpace(ref.Name),
				Source:   ContactSourceOnDutyPrimary,
			}
		}
	} else if ref, ok := s.queryOnDutyPrimary(ctx); ok {
		return ContactAdmin{
			MemberID: ref.MemberID,
			Name:     ref.Name,
			Source:   ContactSourceOnDutyPrimary,
		}
	}

	// 2. Hub owner via injected OwnerResolver port or SQLite hub_owner fallback.
	if s.owner != nil {
		if ref, ok, err := s.owner.HubOwner(ctx); err == nil && ok && strings.TrimSpace(ref.Name) != "" {
			return ContactAdmin{
				MemberID: ref.MemberID,
				Name:     strings.TrimSpace(ref.Name),
				Source:   ContactSourceHubOwner,
			}
		}
	} else if ref, ok := s.queryHubOwner(ctx); ok {
		return ContactAdmin{
			MemberID: ref.MemberID,
			Name:     ref.Name,
			Source:   ContactSourceHubOwner,
		}
	}

	return ContactAdmin{
		Name:   DefaultContactAdminName,
		Source: ContactSourceDefault,
	}
}

func (s *Service) queryOnDutyPrimary(ctx context.Context) (MemberRef, bool) {
	nowMs := s.now().UTC().UnixMilli()
	var ref MemberRef
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT m.id, m.name
			   FROM on_duty_slot s
			   JOIN on_duty_roster r ON r.id = s.roster_id
			   JOIN member m ON m.id = s.member_id
			  WHERE r.enabled = 1
			    AND s.kind = 'primary'
			    AND s.starts_at <= ?
			    AND s.ends_at > ?
			    AND m.status = 'active'
			  ORDER BY s.starts_at DESC
			  LIMIT 1`,
			nowMs, nowMs,
		).Scan(&ref.MemberID, &ref.Name)
	})
	if err != nil || strings.TrimSpace(ref.Name) == "" {
		return MemberRef{}, false
	}
	ref.Name = strings.TrimSpace(ref.Name)
	return ref, true
}

func (s *Service) queryHubOwner(ctx context.Context) (MemberRef, bool) {
	var ref MemberRef
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT m.id, m.name
			   FROM hub_owner ho
			   JOIN member m ON m.id = ho.member_id
			  WHERE ho.id = 1
			  LIMIT 1`,
		).Scan(&ref.MemberID, &ref.Name)
	})
	if err != nil || strings.TrimSpace(ref.Name) == "" {
		return MemberRef{}, false
	}
	ref.Name = strings.TrimSpace(ref.Name)
	return ref, true
}

func (s *Service) lookupMemberName(ctx context.Context, memberID string) string {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return ""
	}
	var name string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, memberID).Scan(&name)
	})
	if err != nil || strings.TrimSpace(name) == "" {
		return memberID
	}
	return strings.TrimSpace(name)
}
