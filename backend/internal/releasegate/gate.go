package releasegate

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// WireErrorReason is the wait / refusal reason emitted when an upload job is held
// pending completion of the WP-516 accessibility and localization release checklist.
const WireErrorReason = "checklist_incomplete"

// ErrChecklistIncomplete is returned when an upload job attempts to dispatch before
// all required WP-516 release QA checklist items are satisfied and signed off.
var ErrChecklistIncomplete = errors.New(WireErrorReason)

// Canonical R22 required locales for bilingual release screenshot coverage.
const (
	LocaleEN     = "en"
	LocaleZhHans = "zh-Hans"
)

// RequiredLocales returns the canonical R22 bilingual locale set.
func RequiredLocales() []string {
	return []string{LocaleEN, LocaleZhHans}
}

// ScreenReader identifies an assistive-technology platform pass (Master Plan 23.16).
type ScreenReader string

const (
	ScreenReaderVoiceOver ScreenReader = "voiceover"
	ScreenReaderTalkBack  ScreenReader = "talkback"
	ScreenReaderNarrator  ScreenReader = "narrator"
)

// DefaultScreenReaders returns all three required platform screen-reader passes.
func DefaultScreenReaders() []ScreenReader {
	return []ScreenReader{
		ScreenReaderVoiceOver,
		ScreenReaderTalkBack,
		ScreenReaderNarrator,
	}
}

// AllPages returns the canonical 30 Guild Hall pages P01–P30 (Master Plan 23.16).
func AllPages() []string {
	pages := make([]string, 30)
	for i := 0; i < 30; i++ {
		pages[i] = fmt.Sprintf("P%02d", i+1)
	}
	return pages
}

// ScreenshotEvidence records a captured screenshot artifact for a single (page, locale).
type ScreenshotEvidence struct {
	PageID      string    `json:"page_id"`
	Locale      string    `json:"locale"` // must be "en" or "zh-Hans" (R22)
	Platform    string    `json:"platform,omitempty"`
	ArtifactRef string    `json:"artifact_ref"`
	JobID       string    `json:"job_id,omitempty"`
	CapturedAt  time.Time `json:"captured_at"`
}

// ScreenReaderSignOff records a human-verified assistive-technology pass.
type ScreenReaderSignOff struct {
	Tool        ScreenReader `json:"tool"`
	Platform    string       `json:"platform,omitempty"`
	Passed      bool         `json:"passed"`
	SignedOffBy string       `json:"signed_off_by"`
	SignedOffAt time.Time    `json:"signed_off_at"`
	Notes       string       `json:"notes,omitempty"`
}

// Checklist holds the WP-516 accessibility and localization release QA state for a release.
type Checklist struct {
	ReleaseID             string                                   `json:"release_id"`
	AppKey                string                                   `json:"app_key"`
	Version               string                                   `json:"version"`
	RequiredPages         []string                                 `json:"required_pages"`
	RequiredLocales       []string                                 `json:"required_locales"`
	RequiredScreenReaders []ScreenReader                           `json:"required_screen_readers"`
	MinContrastRatio      float64                                  `json:"min_contrast_ratio"`
	Screenshots           map[string]map[string]ScreenshotEvidence `json:"screenshots"` // page -> locale -> evidence
	ScreenReaders         map[ScreenReader]ScreenReaderSignOff     `json:"screen_readers"`
	Contrast              *ContrastReport                          `json:"contrast,omitempty"`
}

// NewChecklist initializes a WP-516 release QA checklist with defaults (P01–P30 when
// pages is nil, en + zh-Hans, VoiceOver + TalkBack + Narrator, and >= 4.5:1 contrast).
func NewChecklist(releaseID, appKey, version string, pages []string, readers []ScreenReader) *Checklist {
	if len(pages) == 0 {
		pages = AllPages()
	} else {
		pages = append([]string(nil), pages...)
	}
	if len(readers) == 0 {
		readers = DefaultScreenReaders()
	} else {
		readers = append([]ScreenReader(nil), readers...)
	}
	return &Checklist{
		ReleaseID:             releaseID,
		AppKey:                appKey,
		Version:               version,
		RequiredPages:         pages,
		RequiredLocales:       RequiredLocales(),
		RequiredScreenReaders: readers,
		MinContrastRatio:      MinWCAGNormalTextContrast,
		Screenshots:           make(map[string]map[string]ScreenshotEvidence),
		ScreenReaders:         make(map[ScreenReader]ScreenReaderSignOff),
	}
}

// RecordScreenshot records a screenshot artifact for (pageID, locale).
// Enforces R22: rejects legacy "zh-CN" in favor of "zh-Hans".
func (c *Checklist) RecordScreenshot(ev ScreenshotEvidence) error {
	page := strings.TrimSpace(ev.PageID)
	locale := strings.TrimSpace(ev.Locale)
	if page == "" {
		return fmt.Errorf("releasegate: screenshot page_id is required")
	}
	if locale == "zh-CN" {
		return fmt.Errorf("releasegate: invalid locale %q (use %q per R22)", locale, LocaleZhHans)
	}
	if locale != LocaleEN && locale != LocaleZhHans {
		return fmt.Errorf("releasegate: unsupported locale %q (expected %q or %q)", locale, LocaleEN, LocaleZhHans)
	}
	if strings.TrimSpace(ev.ArtifactRef) == "" {
		return fmt.Errorf("releasegate: screenshot artifact_ref is required for %s/%s", page, locale)
	}
	if ev.CapturedAt.IsZero() {
		ev.CapturedAt = time.Now().UTC()
	}
	if c.Screenshots == nil {
		c.Screenshots = make(map[string]map[string]ScreenshotEvidence)
	}
	if c.Screenshots[page] == nil {
		c.Screenshots[page] = make(map[string]ScreenshotEvidence)
	}
	ev.PageID = page
	ev.Locale = locale
	c.Screenshots[page][locale] = ev
	return nil
}

// SignOffScreenReader records a person's VoiceOver, TalkBack, or Narrator pass.
func (c *Checklist) SignOffScreenReader(s ScreenReaderSignOff) error {
	switch s.Tool {
	case ScreenReaderVoiceOver, ScreenReaderTalkBack, ScreenReaderNarrator:
	default:
		return fmt.Errorf("releasegate: unknown screen reader %q", s.Tool)
	}
	signer := strings.TrimSpace(s.SignedOffBy)
	if signer == "" {
		return fmt.Errorf("releasegate: signed_off_by (human member id) is required for %s", s.Tool)
	}
	if strings.EqualFold(signer, "agent") || strings.HasPrefix(strings.ToLower(signer), "agent:") {
		return fmt.Errorf("releasegate: screen reader sign-off for %s must be recorded by a person, not an agent", s.Tool)
	}
	if s.SignedOffAt.IsZero() {
		s.SignedOffAt = time.Now().UTC()
	}
	if c.ScreenReaders == nil {
		c.ScreenReaders = make(map[ScreenReader]ScreenReaderSignOff)
	}
	s.SignedOffBy = signer
	c.ScreenReaders[s.Tool] = s
	return nil
}

// RecordContrastReport attaches a contrast check result to the checklist.
func (c *Checklist) RecordContrastReport(rep *ContrastReport) error {
	if rep == nil {
		return fmt.Errorf("releasegate: contrast report is required")
	}
	c.Contrast = rep
	return nil
}

// MissingItem describes one unsatisfied requirement blocking upload dispatch.
type MissingItem struct {
	Category string `json:"category"` // "screenshot" | "screen_reader" | "contrast"
	Item     string `json:"item"`
	Detail   string `json:"detail"`
}

// GateDecision is the evaluation result for a build/release job dispatch check.
type GateDecision struct {
	Allowed     bool          `json:"allowed"`
	JobKind     string        `json:"job_kind"`
	JobState    string        `json:"job_state"`   // "Ready" or "Held"
	WaitReason  string        `json:"wait_reason"` // "" or "checklist_incomplete"
	Missing     []MissingItem `json:"missing,omitempty"`
	EvaluatedAt time.Time     `json:"evaluated_at"`
}

// GateError wraps ErrChecklistIncomplete with the full GateDecision and missing items.
type GateError struct {
	Decision *GateDecision
}

func (e *GateError) Error() string {
	if e.Decision == nil || len(e.Decision.Missing) == 0 {
		return WireErrorReason + ": accessibility and localization release checklist is incomplete"
	}
	first := e.Decision.Missing[0]
	return fmt.Sprintf("%s: upload held waiting for %d checklist item(s) (first: [%s] %s — %s)",
		WireErrorReason, len(e.Decision.Missing), first.Category, first.Item, first.Detail)
}

func (e *GateError) Unwrap() error { return ErrChecklistIncomplete }

// Reason returns the canonical lower_snake wire reason (`checklist_incomplete`).
func (e *GateError) Reason() string { return WireErrorReason }

// EvaluateUploadGate checks whether jobKind may dispatch given checklist.
// Only `upload` jobs are gated by WP-516; non-upload jobs (`compile`, `test`, `ui-test`,
// `package`, `release`) proceed so screenshot and contrast jobs can run before upload.
func EvaluateUploadGate(jobKind string, c *Checklist) (*GateDecision, error) {
	kind := strings.ToLower(strings.TrimSpace(jobKind))
	now := time.Now().UTC()

	if kind != "upload" {
		return &GateDecision{
			Allowed:     true,
			JobKind:     kind,
			JobState:    "Ready",
			EvaluatedAt: now,
		}, nil
	}

	if c == nil {
		dec := &GateDecision{
			Allowed:    false,
			JobKind:    kind,
			JobState:   "Held",
			WaitReason: WireErrorReason,
			Missing: []MissingItem{{
				Category: "checklist",
				Item:     "release_checklist",
				Detail:   "accessibility and localization checklist has not been initialized",
			}},
			EvaluatedAt: now,
		}
		return dec, &GateError{Decision: dec}
	}

	var missing []MissingItem

	// 1. Bilingual screenshot coverage: en + zh-Hans for every required page.
	locales := c.RequiredLocales
	if len(locales) == 0 {
		locales = RequiredLocales()
	}
	pages := append([]string(nil), c.RequiredPages...)
	sort.Strings(pages)
	for _, page := range pages {
		byLoc := c.Screenshots[page]
		for _, loc := range locales {
			ev, ok := byLoc[loc]
			if !ok || strings.TrimSpace(ev.ArtifactRef) == "" {
				missing = append(missing, MissingItem{
					Category: "screenshot",
					Item:     fmt.Sprintf("%s:%s", page, loc),
					Detail:   fmt.Sprintf("missing %s screenshot artifact for page %s", loc, page),
				})
			}
		}
	}

	// 2. Assistive technology passes: VoiceOver, TalkBack, Narrator recorded by a person.
	readers := c.RequiredScreenReaders
	if len(readers) == 0 {
		readers = DefaultScreenReaders()
	}
	for _, tool := range readers {
		signOff, ok := c.ScreenReaders[tool]
		if !ok {
			missing = append(missing, MissingItem{
				Category: "screen_reader",
				Item:     string(tool),
				Detail:   fmt.Sprintf("%s accessibility pass has not been signed off", tool),
			})
			continue
		}
		if !signOff.Passed {
			missing = append(missing, MissingItem{
				Category: "screen_reader",
				Item:     string(tool),
				Detail:   fmt.Sprintf("%s accessibility pass failed (recorded by %s)", tool, signOff.SignedOffBy),
			})
		} else if strings.TrimSpace(signOff.SignedOffBy) == "" {
			missing = append(missing, MissingItem{
				Category: "screen_reader",
				Item:     string(tool),
				Detail:   fmt.Sprintf("%s sign-off missing human reviewer identity", tool),
			})
		}
	}

	// 3. Contrast check >= 4.5:1 (WCAG 2.1 AA normal text).
	minRatio := c.MinContrastRatio
	if minRatio <= 0 {
		minRatio = MinWCAGNormalTextContrast
	}
	switch {
	case c.Contrast == nil:
		missing = append(missing, MissingItem{
			Category: "contrast",
			Item:     "design/tokens.json",
			Detail:   fmt.Sprintf("contrast check (>= %.1f:1) has not been executed", minRatio),
		})
	case !c.Contrast.Passed || c.Contrast.MinRatio < minRatio:
		missing = append(missing, MissingItem{
			Category: "contrast",
			Item:     "design/tokens.json",
			Detail:   fmt.Sprintf("contrast check failed: min ratio %.2f:1 < %.1f:1 (%d failing pair(s))", c.Contrast.MinRatio, minRatio, len(c.Contrast.Failures)),
		})
	}

	if len(missing) > 0 {
		dec := &GateDecision{
			Allowed:     false,
			JobKind:     kind,
			JobState:    "Held",
			WaitReason:  WireErrorReason,
			Missing:     missing,
			EvaluatedAt: now,
		}
		return dec, &GateError{Decision: dec}
	}

	return &GateDecision{
		Allowed:     true,
		JobKind:     kind,
		JobState:    "Ready",
		EvaluatedAt: now,
	}, nil
}

// RenderReleaseCardSection formats the WP-516 accessibility & localization section for a release card.
func RenderReleaseCardSection(c *Checklist) string {
	dec, _ := EvaluateUploadGate("upload", c)
	var b strings.Builder
	b.WriteString("### Accessibility & Localization Release Checklist (WP-516)\n\n")
	if dec.Allowed {
		b.WriteString("- **Upload Gate:** `READY` (all required accessibility & localization items signed off)\n")
	} else {
		fmt.Fprintf(&b, "- **Upload Gate:** `HELD` (`%s` — %d item(s) remaining)\n", dec.WaitReason, len(dec.Missing))
	}

	totalShots := len(c.RequiredPages) * len(c.RequiredLocales)
	presentShots := 0
	for _, p := range c.RequiredPages {
		for _, loc := range c.RequiredLocales {
			if ev, ok := c.Screenshots[p][loc]; ok && ev.ArtifactRef != "" {
				presentShots++
			}
		}
	}
	fmt.Fprintf(&b, "- **Bilingual Screenshots (`en` + `zh-Hans`):** %d/%d captured\n", presentShots, totalShots)

	for _, tool := range c.RequiredScreenReaders {
		if s, ok := c.ScreenReaders[tool]; ok && s.Passed {
			fmt.Fprintf(&b, "- **%s:** PASS (signed off by `%s`)\n", tool, s.SignedOffBy)
		} else if ok {
			fmt.Fprintf(&b, "- **%s:** FAIL (recorded by `%s`)\n", tool, s.SignedOffBy)
		} else {
			fmt.Fprintf(&b, "- **%s:** PENDING\n", tool)
		}
	}

	if c.Contrast != nil {
		state := "PASS"
		if !c.Contrast.Passed {
			state = "FAIL"
		}
		fmt.Fprintf(&b, "- **Token Contrast (`>= %.1f:1`):** %s (min measured `%.2f:1` across %d pairs)\n",
			c.MinContrastRatio, state, c.Contrast.MinRatio, len(c.Contrast.Pairs))
	} else {
		fmt.Fprintf(&b, "- **Token Contrast (`>= %.1f:1`):** PENDING\n", c.MinContrastRatio)
	}
	return b.String()
}
