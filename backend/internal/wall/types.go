package wall

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// WallMode is a paired wall device's configured or effective display mode (R51, V6 Q24).
type WallMode string

const (
	ModeFull    WallMode = "full"
	ModeSummary WallMode = "summary"
	ModeAmbient WallMode = "ambient"
)

// WallKind identifies the client runtime of a paired wall device (WP-320).
type WallKind string

const (
	KindAppleTV WallKind = "apple_tv"
	KindWebWall WallKind = "web_wall"
)

// WallStatus reports the live operational status of a wall device in P18 › Walls (WP-320).
type WallStatus string

const (
	StatusOnline  WallStatus = "online"
	StatusOffline WallStatus = "offline"
	StatusRevoked WallStatus = "revoked"
)

// Operational defaults and spec constants (Master Plan C33, Dev Plan §12, WP-304, WP-320).
// Note: no exclusive-window clock literals ever appear here — window times come solely from
// internal/settings (`buildq.exclusive_window`).
const (
	DefaultWallName            = "Team room TV"
	DefaultWallScope           = "all"
	DefaultWallMode            = ModeFull
	DefaultAmbientStart        = "19:00"
	DefaultAmbientEnd          = "04:00"
	DefaultLanguage            = "en"
	DefaultHubWebWallURL       = "https://guildhall.local/wall/"
	DefaultPairingCodeLen      = 6
	DefaultPairingCodeTTL      = 10 * time.Minute
	DefaultRevokedRetention    = 30 * 24 * time.Hour
	DefaultOfflineAfter        = 2 * time.Minute
	DefaultLastSeenWriteMin    = 30 * time.Second
	DefaultMaxUpdatesPerSec    = 4
	DefaultPublishInterval     = 250 * time.Millisecond
	DefaultPreviewFPS          = 1
	DefaultPreviewMinInterval  = time.Second
	DefaultRecentLinesLimit    = 3
	DefaultRecentMaxChars      = 280
	DefaultCodeSnippetMaxChars = 600
	DefaultCodeSnippetMaxLines = 12
	DefaultLogTailMaxLines     = 8
	DefaultLogTailLineMaxChars = 120
	DefaultMaxNameChars        = 120

	// Canonical i18n guidance keys (Dev Plan §12.13, §22 WP-320).
	GuidanceKeyPairOnHub       = "wall.pair.onHub"
	GuidanceKeyPreviewNotOnHub = "wall.preview.notOnHub"
	GuidanceKeyWebWallOnHub    = "wall.onHub.guidance"
	GuidanceKeyAdminWallsOnHub = "admin.walls.onHub"

	// Stream topic and event names (contracts/proto/guildhall/v1/stream.proto).
	TopicWall        = "wall"
	EventWallUpdated = "wall.updated"

	// Policy permission required for wall administration (admin / super_admin via internal/policy).
	PermissionWallAdmin = "hub.operate"

	// Audit action names (Master Plan C11, C33; WP-320).
	AuditActionWallPaired    = "wall.paired"
	AuditActionWallUpdated   = "wall.updated"
	AuditActionWallRevoked   = "wall.revoked"
	AuditActionSettingChange = "setting.changed"
)

// Valid reports whether m is a valid WallMode.
func (m WallMode) Valid() bool {
	return m == ModeFull || m == ModeSummary || m == ModeAmbient
}

// ParseMode parses a string mode; empty defaults to ModeFull (R51).
func ParseMode(raw string) (WallMode, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "full":
		return ModeFull, nil
	case "summary":
		return ModeSummary, nil
	case "ambient":
		return ModeAmbient, nil
	default:
		return "", newInvalidArg(fmt.Sprintf("invalid wall mode %q (want full, summary, or ambient)", raw))
	}
}

// ToProto converts m to guildhall.v1.WallMode.
func (m WallMode) ToProto() v1.WallMode {
	switch m {
	case ModeSummary:
		return v1.WallMode_WALL_MODE_SUMMARY
	case ModeAmbient:
		return v1.WallMode_WALL_MODE_AMBIENT
	default:
		return v1.WallMode_WALL_MODE_FULL
	}
}

// ModeFromProto converts guildhall.v1.WallMode to WallMode (UNSPECIFIED -> ModeFull per R51).
func ModeFromProto(m v1.WallMode) (WallMode, error) {
	switch m {
	case v1.WallMode_WALL_MODE_UNSPECIFIED, v1.WallMode_WALL_MODE_FULL:
		return ModeFull, nil
	case v1.WallMode_WALL_MODE_SUMMARY:
		return ModeSummary, nil
	case v1.WallMode_WALL_MODE_AMBIENT:
		return ModeAmbient, nil
	default:
		return "", newInvalidArg(fmt.Sprintf("unknown wall mode %v", m))
	}
}

// Valid reports whether k is a valid WallKind.
func (k WallKind) Valid() bool {
	return k == KindAppleTV || k == KindWebWall
}

// ParseKind parses a WallKind; empty defaults to KindAppleTV.
func ParseKind(raw string) (WallKind, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "apple_tv", "tvos", "appletv":
		return KindAppleTV, nil
	case "web_wall", "web", "browser":
		return KindWebWall, nil
	default:
		return "", newInvalidArg(fmt.Sprintf("invalid wall kind %q (want apple_tv or web_wall)", raw))
	}
}

// NormalizeLanguage canonicalizes locale identifiers per R22 (`zh-Hans` or `en`).
func NormalizeLanguage(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "zh" || strings.HasPrefix(low, "zh-") || strings.HasPrefix(low, "zh_") {
		return "zh-Hans"
	}
	return "en"
}

// NormalizeScope validates and canonicalizes wall scope (`all` or `project:<id>[,<id>...]`).
// When projectIDs is non-empty it takes precedence over rawScope.
func NormalizeScope(rawScope string, projectIDs []string) (canonical string, ids []string, err error) {
	if len(projectIDs) > 0 {
		return normalizeProjectIDs(projectIDs)
	}
	s := strings.TrimSpace(rawScope)
	if s == "" || strings.EqualFold(s, DefaultWallScope) {
		return DefaultWallScope, nil, nil
	}
	var rawList string
	switch {
	case strings.HasPrefix(s, "project:"):
		rawList = strings.TrimPrefix(s, "project:")
	case strings.HasPrefix(s, "projects:"):
		rawList = strings.TrimPrefix(s, "projects:")
	default:
		return "", nil, newInvalidArg(fmt.Sprintf("invalid wall scope %q (want \"all\" or \"project:<id>\")", rawScope))
	}
	parts := strings.Split(rawList, ",")
	return normalizeProjectIDs(parts)
}

func normalizeProjectIDs(raw []string) (string, []string, error) {
	seen := make(map[string]struct{}, len(raw))
	ids := make([]string, 0, len(raw))
	for _, p := range raw {
		id := strings.TrimSpace(p)
		if id == "" {
			continue
		}
		if strings.ContainsAny(id, " \t\r\n,") {
			return "", nil, newInvalidArg(fmt.Sprintf("invalid project id %q in wall scope", id))
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return "", nil, newInvalidArg("wall project scope must name at least one project id")
	}
	slices.Sort(ids)
	return "project:" + strings.Join(ids, ","), ids, nil
}

// ParseHHMM validates and parses an HH:MM 24-hour clock string (00:00..23:59) into minutes since midnight.
func ParseHHMM(raw string) (minutes int, canonical string, ok bool) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, "", false
	}
	if len(parts[0]) < 1 || len(parts[0]) > 2 || len(parts[1]) != 2 {
		return 0, "", false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, "", false
	}
	return h*60 + m, fmt.Sprintf("%02d:%02d", h, m), true
}

// ValidateAmbientStart validates an optional ambient_start string.
// nil returns nil (clear / unset); empty string returns nil ("Never"); non-empty must be HH:MM.
func ValidateAmbientStart(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return nil, nil
	}
	_, canon, ok := ParseHHMM(s)
	if !ok {
		return nil, newInvalidArg(fmt.Sprintf("invalid ambient_start %q (want HH:MM or empty)", *raw))
	}
	return &canon, nil
}

// WallDevice is the rich domain model for a paired (or recently revoked) TV wall device.
type WallDevice struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Kind            WallKind   `json:"kind"`
	Scope           string     `json:"scope"`
	ScopeProjectIDs []string   `json:"scope_project_ids,omitempty"`
	Mode            WallMode   `json:"mode"`
	AmbientStart    *string    `json:"ambient_start,omitempty"`
	Language        string     `json:"language"`
	AppVersion      string     `json:"app_version"`
	PairedBy        string     `json:"paired_by"`
	PairedAt        *int64     `json:"paired_at,omitempty"`
	LastSeen        *int64     `json:"last_seen,omitempty"`
	RevokedAt       *int64     `json:"revoked_at,omitempty"`
	RevokedBy       string     `json:"revoked_by,omitempty"`
	RevokeReason    string     `json:"revoke_reason,omitempty"`
	Status          WallStatus `json:"status"`
	Version         int64      `json:"version"`
}

// Clone returns a deep copy of d.
func (d WallDevice) Clone() WallDevice {
	cp := d
	cp.ScopeProjectIDs = slices.Clone(d.ScopeProjectIDs)
	if d.AmbientStart != nil {
		v := *d.AmbientStart
		cp.AmbientStart = &v
	}
	if d.PairedAt != nil {
		v := *d.PairedAt
		cp.PairedAt = &v
	}
	if d.LastSeen != nil {
		v := *d.LastSeen
		cp.LastSeen = &v
	}
	if d.RevokedAt != nil {
		v := *d.RevokedAt
		cp.RevokedAt = &v
	}
	return cp
}

// MatchesProject reports whether projectID is inside the wall's configured project scope.
func (d WallDevice) MatchesProject(projectID string) bool {
	if len(d.ScopeProjectIDs) == 0 {
		return true
	}
	return slices.Contains(d.ScopeProjectIDs, projectID)
}

// ToProto converts d to the wire protobuf *v1.WallDevice.
func (d WallDevice) ToProto() *v1.WallDevice {
	out := &v1.WallDevice{
		Id:         d.ID,
		Name:       d.Name,
		Scope:      d.Scope,
		Mode:       d.Mode.ToProto(),
		AppVersion: d.AppVersion,
		PairedBy:   d.PairedBy,
		Version:    d.Version,
	}
	if d.AmbientStart != nil {
		out.AmbientStart = proto.String(*d.AmbientStart)
	}
	if d.LastSeen != nil {
		out.LastSeen = proto.Int64(*d.LastSeen)
	}
	if d.RevokedAt != nil {
		out.RevokedAt = proto.Int64(*d.RevokedAt)
	}
	return out
}

// PairingCode is a short-lived 6-character pairing code shown on a TV or web wall screen.
type PairingCode struct {
	Code       string   `json:"code"`
	Kind       WallKind `json:"kind"`
	IsHubLocal bool     `json:"is_hub_local"`
	AppVersion string   `json:"app_version,omitempty"`
	ApprovedBy string   `json:"approved_by,omitempty"`
	CreatedAt  int64    `json:"created_at"`
	ExpiresAt  int64    `json:"expires_at"`
}

// CreatePairingCodeInput configures generation of a new 6-character wall pairing code.
type CreatePairingCodeInput struct {
	Kind       WallKind
	IsHubLocal bool
	AppVersion string
	ApprovedBy string // optional admin member ID pre-approving the pairing
}

// PairWallInput carries parameters to exchange a 6-character pairing code for a wall device and token.
type PairWallInput struct {
	IdempotencyKey  string
	PairingCode     string
	ActorID         string   // admin / super_admin pairing the wall (from session or caller)
	Name            string   // defaults to "Team room TV"
	Kind            WallKind // optional override; defaults to pairing code's kind (apple_tv)
	Scope           string   // defaults to "all"
	ScopeProjectIDs []string // optional explicit list of project IDs
	Mode            WallMode // defaults to ModeFull (V6 Q24 / R51)
	AmbientStart    *string  // nil -> default "19:00"; pointer to "" -> clear (nil)
	AmbientStartSet bool     // distinguishes omitted (default 19:00) from explicit nil/"" (never)
	Language        string   // defaults to "en"
	AppVersion      string
	IsHubLocal      bool // true when request originates from the hub itself
}

// PairWallResult returns the newly paired WallDevice and its opaque wall bearer token.
type PairWallResult struct {
	Device    WallDevice
	WallToken string // returned once on pairing; never logged or stored in plaintext
}

// UpdateWallInput carries partial edits to an existing wall device (AdminService.UpdateWall / WP-320).
type UpdateWallInput struct {
	IdempotencyKey  string
	WallID          string
	Name            *string
	Scope           *string
	ScopeProjectIDs []string
	ScopeIDsSet     bool
	Mode            *WallMode
	AmbientStart    *string // non-nil pointer to "" clears ambient_start; HH:MM sets it
	AmbientStartSet bool
	Language        *string
	ExpectedVersion int64 // > 0 enforces optimistic concurrency (aborted/version_conflict)
}

// RevokeWallInput identifies a wall device to revoke immediately.
type RevokeWallInput struct {
	IdempotencyKey string
	WallID         string
	Reason         string
}

// PreviewInput requests a low-frame-rate (1 fps) preview frame for P18 › Walls (WP-320).
type PreviewInput struct {
	WallID string // empty -> default Full mode preview for all shared projects (C33)
}

// WallPreview is the preview payload rendered for P18 › Walls (WP-320).
type WallPreview struct {
	WallID          string           `json:"wall_id,omitempty"`
	Device          *WallDevice      `json:"device,omitempty"`
	EffectiveMode   WallMode         `json:"effective_mode"`
	Snapshot        *v1.WallSnapshot `json:"-"`
	Detail          *SnapshotDetail  `json:"detail"`
	NotOnHub        bool             `json:"not_on_hub"`
	NotOnHubNoteKey string           `json:"not_on_hub_note_key,omitempty"`
	RecommendedFPS  int              `json:"recommended_fps"`
	RefreshAfterMs  int64            `json:"refresh_after_ms"`
	Cached          bool             `json:"cached"`
	RenderedAt      int64            `json:"rendered_at"`
}

// WallHeader carries the top-line wall counters answering the three team-room questions (C33).
type WallHeader struct {
	ProjectsRunning int32 `json:"projects_running"`
	AgentsWorking   int32 `json:"agents_working"`
	ThreadsLive     int32 `json:"threads_live"`
	PeopleOnline    int32 `json:"people_online"`
}

// QueuedJobSummary describes the running build job or one of the next two queued jobs in the wall footer.
type QueuedJobSummary struct {
	JobID      string   `json:"job_id"`
	Kind       string   `json:"kind"`
	ProjectID  string   `json:"project_id,omitempty"`
	Title      string   `json:"title,omitempty"` // scrubbed in summary/ambient or if private-thread job
	Route      string   `json:"route"`
	RouteLabel string   `json:"route_label"` // "hub" | "node: <name>" | "cloud: <runner name>" | "window"
	Position   int32    `json:"position"`
	EtaAt      *int64   `json:"eta_at,omitempty"`
	WaitReason string   `json:"wait_reason,omitempty"`
	LogTail    []string `json:"log_tail,omitempty"` // populated in full mode only
}

// BuildQueueFooter carries the live build queue footer including running job, next 2 queued jobs,
// cloud route labels, and the dynamic exclusive window line (WP-304, V6).
type BuildQueueFooter struct {
	Length        int32              `json:"length"`
	Running       *QueuedJobSummary  `json:"running,omitempty"`
	NextQueued    []QueuedJobSummary `json:"next_queued,omitempty"`
	WaitingCount  int32              `json:"waiting_count"`
	WindowStart   string             `json:"window_start"`
	WindowEnd     string             `json:"window_end"`
	WindowEnabled bool               `json:"window_enabled"`
	WindowActive  bool               `json:"window_active"`
	WindowLine    string             `json:"window_line,omitempty"`
	WindowLineKey string             `json:"window_line_key,omitempty"`
	RunNowByName  string             `json:"run_now_by_name,omitempty"`
	RunNowAt      *int64             `json:"run_now_at,omitempty"`
}

// DaySummary holds today's shared-only activity totals for ambient mode (C33, §12.1).
type DaySummary struct {
	Date              string `json:"date"`
	SharedThreadsLive int32  `json:"shared_threads_live"`
	TurnsCompleted    int32  `json:"turns_completed"`
	BuildsSucceeded   int32  `json:"builds_succeeded"`
	BuildsFailed      int32  `json:"builds_failed"`
	PRsMerged         int32  `json:"prs_merged"`
	ActiveProjects    int32  `json:"active_projects"`
}

// ScheduleEntry describes one upcoming schedule item shown in ambient mode ("tomorrow's schedule").
type ScheduleEntry struct {
	Kind        string `json:"kind"`
	Label       string `json:"label"`
	ScheduledAt string `json:"scheduled_at"` // HH:MM hub local time
	Date        string `json:"date"`         // YYYY-MM-DD hub local date
}

// AmbientSummary holds ambient-mode day summary and tomorrow's schedule (never private threads).
type AmbientSummary struct {
	DaySummary       DaySummary      `json:"day_summary"`
	TomorrowSchedule []ScheduleEntry `json:"tomorrow_schedule"`
}

// SnapshotDetail wraps the canonical protobuf *v1.WallSnapshot together with the full C33/WP-304
// footer, header, and ambient projection data.
type SnapshotDetail struct {
	Snapshot        *v1.WallSnapshot `json:"-"`
	EffectiveMode   WallMode         `json:"effective_mode"`
	ConfiguredMode  WallMode         `json:"configured_mode"`
	Scope           string           `json:"scope"`
	ScopeProjectIDs []string         `json:"scope_project_ids,omitempty"`
	Language        string           `json:"language"`
	Header          WallHeader       `json:"header"`
	QueueFooter     BuildQueueFooter `json:"queue_footer"`
	Ambient         *AmbientSummary  `json:"ambient,omitempty"`
	GeneratedAt     int64            `json:"generated_at"`
}

// LegacyMigrationResult summarizes one-time execution of EnsureLegacyDevicesDefaultFull.
type LegacyMigrationResult struct {
	UpdatedCount int      `json:"updated_count"`
	UpdatedIDs   []string `json:"updated_ids,omitempty"`
	AlreadyRan   bool     `json:"already_ran"`
}
