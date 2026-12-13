package releasecut

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Channel identifies a Guild Hall release channel (Master Plan Part 23.1, Part 22.6).
type Channel string

const (
	ChannelDev     Channel = "dev"
	ChannelStaging Channel = "staging"
	ChannelProd    Channel = "prod"
)

// Valid reports whether c is one of dev, staging, or prod.
func (c Channel) Valid() bool {
	return c == ChannelDev || c == ChannelStaging || c == ChannelProd
}

// Platform identifies one native client release platform.
type Platform string

const (
	PlatformIOS     Platform = "ios"
	PlatformIPadOS  Platform = "ipados"
	PlatformMacOS   Platform = "macos"
	PlatformAndroid Platform = "android"
	PlatformWindows Platform = "windows"
)

// CanonicalFivePlatforms lists the five Guild Hall native release platforms in deterministic order.
var CanonicalFivePlatforms = []Platform{
	PlatformIOS,
	PlatformIPadOS,
	PlatformMacOS,
	PlatformAndroid,
	PlatformWindows,
}

// StoreAccountPlatform returns the developer_account platform key governing store publishing
// for this client platform ("apple", "google_play", or "windows").
func (p Platform) StoreAccountPlatform() string {
	switch p {
	case PlatformIOS, PlatformIPadOS, PlatformMacOS:
		return "apple"
	case PlatformAndroid:
		return "google_play"
	case PlatformWindows:
		return "windows"
	default:
		return string(p)
	}
}

// ChannelTracks maps a release channel to per-platform distribution tracks (WP-501 step 1).
type ChannelTracks struct {
	Channel Channel             `json:"channel"`
	Tracks  map[Platform]string `json:"tracks"`
}

// TrackMapping returns the normative store/distribution track mapping for a release channel.
// Staging maps to TestFlight internal and Google Play internal; prod maps to App Store and Play production.
func TrackMapping(ch Channel) (ChannelTracks, error) {
	switch ch {
	case ChannelDev:
		return ChannelTracks{
			Channel: ChannelDev,
			Tracks: map[Platform]string{
				PlatformIOS:     "adhoc_dev",
				PlatformIPadOS:  "adhoc_dev",
				PlatformMacOS:   "sparkle_dev",
				PlatformAndroid: "apk_dev",
				PlatformWindows: "sideload_dev",
			},
		}, nil
	case ChannelStaging:
		return ChannelTracks{
			Channel: ChannelStaging,
			Tracks: map[Platform]string{
				PlatformIOS:     "testflight_internal",
				PlatformIPadOS:  "testflight_internal",
				PlatformMacOS:   "sparkle_staging",
				PlatformAndroid: "play_internal",
				PlatformWindows: "sideload_staging",
			},
		}, nil
	case ChannelProd:
		return ChannelTracks{
			Channel: ChannelProd,
			Tracks: map[Platform]string{
				PlatformIOS:     "app_store_production",
				PlatformIPadOS:  "app_store_production",
				PlatformMacOS:   "sparkle_production",
				PlatformAndroid: "play_production",
				PlatformWindows: "store_production",
			},
		}, nil
	default:
		return ChannelTracks{}, &WireError{
			Reason:  ReasonInvalidChannel,
			Message: fmt.Sprintf("unsupported release channel %q (want dev, staging, or prod)", ch),
		}
	}
}

// Canonical lower_snake wire error reasons (R1, R44).
const (
	ReasonInvalidArgument           = "invalid_argument"
	ReasonInvalidVersion            = "invalid_version"
	ReasonInvalidChannel            = "invalid_channel"
	ReasonAppNotFound               = "app_not_found"
	ReasonVersionMismatch           = "version_mismatch"
	ReasonDeveloperAccountUnconfirm = "developer_account_unconfirmed"
	ReasonNoPlatforms               = "no_release_platforms"
	ReasonPreReleaseCheckFailed     = "prerelease_check_failed"
	AuditActionReleaseCut           = "release.cut"
)

// WireError carries a canonical lower_snake reason (R1) alongside context.
type WireError struct {
	Reason  string
	Message string
	Err     error
}

func (e *WireError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Reason, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Reason, e.Message)
}

func (e *WireError) Unwrap() error { return e.Err }

// ReasonOf extracts the lower_snake wire reason if err is a *WireError.
func ReasonOf(err error) string {
	var we *WireError
	if errors.As(err, &we) {
		return we.Reason
	}
	return ""
}

var reSemVer = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// ValidateSemVer checks strict MAJOR.MINOR.PATCH marketing version syntax (Part 23.1).
func ValidateSemVer(v string) error {
	if !reSemVer.MatchString(strings.TrimSpace(v)) {
		return &WireError{
			Reason:  ReasonInvalidVersion,
			Message: fmt.Sprintf("marketing version %q must be MAJOR.MINOR.PATCH", v),
		}
	}
	return nil
}

// AppManifest models `registry/apps/<app>.yaml` for release cutting, compatible with
// `devinfo.AppRegistry` and supporting optional per-platform version declarations to detect drift.
type AppManifest struct {
	Key          string            `yaml:"key" json:"key"`
	DisplayName  DisplayName       `yaml:"display_name" json:"display_name"`
	Owners       []string          `yaml:"owners,omitempty" json:"owners,omitempty"`
	Apple        *AppleSection     `yaml:"apple,omitempty" json:"apple,omitempty"`
	Android      *AndroidSection   `yaml:"android,omitempty" json:"android,omitempty"`
	Windows      *WindowsSection   `yaml:"windows,omitempty" json:"windows,omitempty"`
	Versioning   VersioningSection `yaml:"versioning" json:"versioning"`
	Environments []string          `yaml:"environments,omitempty" json:"environments,omitempty"`
	Platforms    map[string]string `yaml:"platform_versions,omitempty" json:"platform_versions,omitempty"`
}

// DisplayName carries bilingual display names (R22).
type DisplayName struct {
	EN     string `yaml:"en" json:"en"`
	ZhHans string `yaml:"zh-Hans" json:"zh-Hans"`
}

// AppleSection holds Apple identifiers and optional per-platform marketing versions.
type AppleSection struct {
	TeamID           string            `yaml:"team_id" json:"team_id"`
	AccountKey       string            `yaml:"account_key,omitempty" json:"account_key,omitempty"`
	BundleIDs        map[string]string `yaml:"bundle_ids" json:"bundle_ids"`
	MarketingVersion string            `yaml:"marketing_version,omitempty" json:"marketing_version,omitempty"`
}

// AndroidSection holds Android identifiers and optional marketing version override.
type AndroidSection struct {
	ApplicationID    string `yaml:"application_id" json:"application_id"`
	PlayAccount      string `yaml:"play_account,omitempty" json:"play_account,omitempty"`
	PlayTrackStaging string `yaml:"play_track_staging,omitempty" json:"play_track_staging,omitempty"`
	PlayTrackProd    string `yaml:"play_track_prod,omitempty" json:"play_track_prod,omitempty"`
	MarketingVersion string `yaml:"marketing_version,omitempty" json:"marketing_version,omitempty"`
}

// WindowsSection holds Windows MSIX identifiers and optional marketing version override.
type WindowsSection struct {
	IdentityName     string `yaml:"identity_name" json:"identity_name"`
	AccountKey       string `yaml:"account_key,omitempty" json:"account_key,omitempty"`
	Distribution     string `yaml:"distribution,omitempty" json:"distribution,omitempty"`
	MarketingVersion string `yaml:"marketing_version,omitempty" json:"marketing_version,omitempty"`
}

// VersioningSection holds the canonical shared marketing version and build counter key.
type VersioningSection struct {
	Marketing    string            `yaml:"marketing" json:"marketing"`
	BuildCounter string            `yaml:"build_counter" json:"build_counter"`
	PerPlatform  map[string]string `yaml:"per_platform,omitempty" json:"per_platform,omitempty"`
}

// PlatformsDeclared returns all platforms declared by the app manifest in canonical deterministic order.
func (m AppManifest) PlatformsDeclared() []Platform {
	present := make(map[Platform]bool, len(CanonicalFivePlatforms))
	if m.Apple != nil {
		for k := range m.Apple.BundleIDs {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "ios":
				present[PlatformIOS] = true
			case "ipados":
				present[PlatformIPadOS] = true
			case "macos":
				present[PlatformMacOS] = true
			}
		}
	}
	if m.Android != nil && strings.TrimSpace(m.Android.ApplicationID) != "" {
		present[PlatformAndroid] = true
	}
	if m.Windows != nil && strings.TrimSpace(m.Windows.IdentityName) != "" {
		present[PlatformWindows] = true
	}
	out := make([]Platform, 0, len(present))
	for _, p := range CanonicalFivePlatforms {
		if present[p] {
			out = append(out, p)
		}
	}
	return out
}

// ChecklistItem represents one item on the Feishu release checklist card (WP-501 step 3).
type ChecklistItem struct {
	Key     string `json:"key"`
	LabelEN string `json:"label_en"`
	LabelZH string `json:"label_zh"`
	Done    bool   `json:"done"`
	Detail  string `json:"detail,omitempty"`
}

// ReleaseJobSpec describes one platform release job submitted during CutRelease.
type ReleaseJobSpec struct {
	JobID            string   `json:"job_id"`
	AppKey           string   `json:"app_key"`
	Platform         Platform `json:"platform"`
	Channel          Channel  `json:"channel"`
	StoreTrack       string   `json:"store_track"`
	MarketingVersion string   `json:"marketing_version"`
	BuildNumber      int64    `json:"build_number"`
	Tag              string   `json:"tag"`
	Kind             string   `json:"kind"` // always "release"
	DevinfoCommit    string   `json:"devinfo_commit,omitempty"`
}

// PreReleaseStatus summarizes pre-release verification gates checked when cutting a release.
type PreReleaseStatus struct {
	TestsGreen       bool   `json:"tests_green"`
	DevinfoVerifyOK  bool   `json:"devinfo_verify_ok"`
	DevinfoCommit    string `json:"devinfo_commit,omitempty"`
	ExpiriesGT30Days bool   `json:"expiries_gt_30_days"`
	NotesDrafted     bool   `json:"notes_drafted"`
	NotesSummary     string `json:"notes_summary,omitempty"`
}

// AccountConfirmation captures the confirmed developer_account check outcome per platform.
type AccountConfirmation struct {
	Platform   Platform `json:"platform"`
	StoreKind  string   `json:"store_kind"`
	AccountKey string   `json:"account_key"`
	Status     string   `json:"status"`
	Confirmed  bool     `json:"confirmed"`
}

// ReleaseRecord mirrors the SQLite `release` table (Master Plan Part 23.1).
type ReleaseRecord struct {
	ID            string                `json:"id"`
	AppKey        string                `json:"app_key"`
	Version       string                `json:"version"`
	Channel       Channel               `json:"channel"`
	Tag           string                `json:"tag"`
	ThreadID      string                `json:"thread_id,omitempty"`
	State         string                `json:"state"`
	Checklist     []ChecklistItem       `json:"checklist"`
	Jobs          []ReleaseJobSpec      `json:"jobs"`
	Accounts      []AccountConfirmation `json:"accounts"`
	StartedBy     string                `json:"started_by"`
	StartedAt     int64                 `json:"started_at"`
	CardPublished bool                  `json:"card_published"`
}

// CutReleaseInput specifies `guildctl release cut <app> <version>`.
type CutReleaseInput struct {
	AppKey   string
	Version  string
	Channel  Channel
	ThreadID string
	ActorID  string
	Locale   string // "en" or "zh-Hans"
	RepoRef  string // optional commit SHA/ref to tag
	// EnforcePreReleaseGates fails CutRelease if any pre-release checklist gate is false.
	EnforcePreReleaseGates bool
	// RequireWindowsConfirmed enforces a confirmed windows developer_account row (default false when
	// Windows signing provider is none/self_signed_test; true when store-published or required by caller).
	RequireWindowsConfirmed bool
}

// CutReleaseResult is returned by Service.CutRelease.
type CutReleaseResult struct {
	Release       ReleaseRecord    `json:"release"`
	Tag           string           `json:"tag"`
	Jobs          []ReleaseJobSpec `json:"jobs"`
	ChecklistCard map[string]any   `json:"checklist_card"`
}
