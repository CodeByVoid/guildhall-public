package feishu

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// CardKind identifies a Guild Hall Feishu interactive card family (Dev Plan §13, C25, C34, WP-110).
type CardKind string

const (
	CardKindThreadStatus      CardKind = "thread.status"
	CardKindRun               CardKind = "run.status"
	CardKindApprovalWaiting   CardKind = "approval.waiting"
	CardKindReleaseSignOff    CardKind = "release.signoff"
	CardKindBuildResult       CardKind = "build.result"
	CardKindBrief             CardKind = "brief.morning"
	CardKindReport            CardKind = "report.summary"
	CardKindInterrupted       CardKind = "thread.interrupted"
	CardKindExpiryNotice      CardKind = "signing.expiry"
	CardKindInvite            CardKind = "member.invite"
	CardKindOwnershipTransfer CardKind = "ownership.transfer"
	CardKindTwoPerson         CardKind = "twoperson.notice"
	CardKindSoloDelay         CardKind = "twoperson.solo_delay"
	CardKindOnDuty            CardKind = "onduty.notice"
	CardKindHandover          CardKind = "handover.notice"
	CardKindPrivacyNotice     CardKind = "privacy.notice"
	CardKindAlert             CardKind = "alert.card"
)

// Valid Feishu interactive card header color templates.
var validHeaderTemplates = map[string]bool{
	"blue":      true,
	"wathet":    true,
	"turquoise": true,
	"green":     true,
	"yellow":    true,
	"orange":    true,
	"red":       true,
	"carmine":   true,
	"violet":    true,
	"purple":    true,
	"indigo":    true,
	"grey":      true,
	"default":   true,
}

// Card is a Feishu interactive card JSON document.
type Card struct {
	Config   CardConfig       `json:"config"`
	Header   CardHeader       `json:"header"`
	Elements []map[string]any `json:"elements"`
}

// CardConfig configures Feishu card layout and multi-viewer in-place updates.
type CardConfig struct {
	WideScreenMode bool `json:"wide_screen_mode"`
	UpdateMulti    bool `json:"update_multi"`
}

// CardHeader is the card banner title and color template.
type CardHeader struct {
	Template string       `json:"template"`
	Title    CardTextElem `json:"title"`
}

// CardTextElem is a Feishu text leaf element (`plain_text` or `lark_md`).
type CardTextElem struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

// DeepLinkConfig configures base URLs for "Open in Guild Hall" multi-platform card buttons (C34).
type DeepLinkConfig struct {
	// NativeScheme defaults to "guildhall".
	NativeScheme string
	// H5BaseURL is an optional HTTPS base URL for the H5 app registered inside Feishu.
	// When empty, multi_url.url falls back to the native deep link.
	H5BaseURL string
	// AppsDownloadURL is the optional URL for the "Get the apps" button on invite cards.
	AppsDownloadURL string
}

func (d DeepLinkConfig) multiURL(nativePath, h5Path string) map[string]any {
	scheme := strings.TrimSpace(d.NativeScheme)
	if scheme == "" {
		scheme = "guildhall"
	}
	native := scheme + "://" + strings.TrimLeft(nativePath, "/")
	h5 := native
	if base := strings.TrimRight(strings.TrimSpace(d.H5BaseURL), "/"); base != "" {
		h5 = base + "/" + strings.TrimLeft(h5Path, "/")
	}
	return map[string]any{
		"url":         h5,
		"pc_url":      native,
		"ios_url":     native,
		"android_url": native,
	}
}

// MarshalFilteredJSON encodes c as JSON and runs filter across every string leaf (using the
// default output filter if filter is nil), guaranteeing no secret/token/internal host leaves guildd.
func (c Card) MarshalFilteredJSON(filter *OutputFilter) ([]byte, error) {
	if filter == nil {
		filter = defaultFilter
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("feishu: marshal card: %w", err)
	}
	clean, _, err := filter.FilterJSON(raw)
	if err != nil {
		return nil, err
	}
	return clean, nil
}

// ValidateCardJSON verifies that raw is structurally valid Feishu interactive card JSON.
func ValidateCardJSON(raw []byte) error {
	var parsed struct {
		Config   map[string]any   `json:"config"`
		Header   map[string]any   `json:"header"`
		Elements []map[string]any `json:"elements"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("feishu: invalid card json: %w", err)
	}
	if parsed.Header == nil {
		return fmt.Errorf("feishu: card missing header")
	}
	tmpl, _ := parsed.Header["template"].(string)
	if !validHeaderTemplates[tmpl] {
		return fmt.Errorf("feishu: card header template %q is invalid", tmpl)
	}
	title, _ := parsed.Header["title"].(map[string]any)
	if title == nil {
		return fmt.Errorf("feishu: card header missing title")
	}
	if tag, _ := title["tag"].(string); tag != "plain_text" {
		return fmt.Errorf("feishu: card header title tag must be plain_text, got %q", tag)
	}
	if content, _ := title["content"].(string); strings.TrimSpace(content) == "" {
		return fmt.Errorf("feishu: card header title content must not be empty")
	}
	if len(parsed.Elements) == 0 {
		return fmt.Errorf("feishu: card must contain at least one element")
	}
	for i, el := range parsed.Elements {
		tag, _ := el["tag"].(string)
		if tag == "" {
			return fmt.Errorf("feishu: card element %d missing tag", i)
		}
		if tag == "action" {
			actions, _ := el["actions"].([]any)
			if len(actions) == 0 {
				return fmt.Errorf("feishu: card action element %d has no actions", i)
			}
			for j, act := range actions {
				btn, _ := act.(map[string]any)
				if btn == nil || btn["tag"] != "button" {
					return fmt.Errorf("feishu: card action %d.%d must be button", i, j)
				}
				txt, _ := btn["text"].(map[string]any)
				if txt == nil || strings.TrimSpace(fmt.Sprint(txt["content"])) == "" {
					return fmt.Errorf("feishu: card button %d.%d missing text content", i, j)
				}
				_, hasURL := btn["url"]
				_, hasMulti := btn["multi_url"]
				_, hasVal := btn["value"]
				if !hasURL && !hasMulti && !hasVal {
					return fmt.Errorf("feishu: card button %d.%d must carry value, url, or multi_url", i, j)
				}
			}
		}
	}
	return nil
}

func newCard(template, title string, elements []map[string]any, locale Locale) Card {
	elements = append(elements, noteElement(msg(locale, "common.footerNetwork")))
	return Card{
		Config: CardConfig{
			WideScreenMode: true,
			UpdateMulti:    true,
		},
		Header: CardHeader{
			Template: template,
			Title: CardTextElem{
				Tag:     "plain_text",
				Content: title,
			},
		},
		Elements: elements,
	}
}

func mdElement(content string) map[string]any {
	return map[string]any{
		"tag": "div",
		"text": map[string]any{
			"tag":     "lark_md",
			"content": content,
		},
	}
}

func fieldsElement(fields [][2]string) map[string]any {
	items := make([]map[string]any, 0, len(fields))
	for _, kv := range fields {
		if strings.TrimSpace(kv[1]) == "" {
			continue
		}
		items = append(items, map[string]any{
			"is_short": true,
			"text": map[string]any{
				"tag":     "lark_md",
				"content": fmt.Sprintf("**%s**\n%s", kv[0], kv[1]),
			},
		})
	}
	return map[string]any{
		"tag":    "div",
		"fields": items,
	}
}

func actionElement(buttons ...map[string]any) map[string]any {
	return map[string]any{
		"tag":     "action",
		"actions": buttons,
	}
}

func urlButton(label, btnType string, multiURL map[string]any) map[string]any {
	if btnType == "" {
		btnType = "default"
	}
	return map[string]any{
		"tag":  "button",
		"type": btnType,
		"text": map[string]any{
			"tag":     "plain_text",
			"content": label,
		},
		"multi_url": multiURL,
	}
}

func callbackButton(label, btnType string, value map[string]any) map[string]any {
	if btnType == "" {
		btnType = "primary"
	}
	return map[string]any{
		"tag":  "button",
		"type": btnType,
		"text": map[string]any{
			"tag":     "plain_text",
			"content": label,
		},
		"value": value,
	}
}

func noteElement(text string) map[string]any {
	return map[string]any{
		"tag": "note",
		"elements": []map[string]any{
			{
				"tag":     "plain_text",
				"content": text,
			},
		},
	}
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatDurationShort(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	m := int(d / time.Minute)
	s := int((d % time.Minute) / time.Second)
	if s == 0 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dm %ds", m, s)
}

func formatRouteLabel(locale Locale, route, windowStart, windowEnd string) string {
	switch r := strings.TrimSpace(route); r {
	case "", "hub":
		return msg(locale, "build.route.hub")
	case "window":
		return msg(locale, "build.route.window", "start", windowStart, "end", windowEnd)
	default:
		// Preserves "node:<name>" and "cloud:<runner>" verbatim across locales.
		return r
	}
}

// ---------------- 1. Thread Status Card ----------------

// ThreadStatusCardData populates a thread status card (C34, WP-110).
// Private threads MUST never be rendered to Feishu (RenderThreadStatusCard returns ErrPrivateThread).
type ThreadStatusCardData struct {
	ThreadID        string
	Title           string
	IsPrivate       bool
	Status          string // running, queued, waiting_build, waiting_approval, waiting_window, interrupted, done, failed
	ActiveActor     string
	WaitReason      string // optional raw or "exclusive_window" / "heavy_window"
	WindowStart     string // configured window start ({start}), never hardcoded
	WindowEnd       string // configured window end ({end}), never hardcoded
	WindowCountdown string // configured countdown ({countdown})
	QueuePosition   int
	QueueETA        string // formatted clock time when >= 3 samples, empty otherwise
	Route           string // hub | node:<name> | cloud:<runner> | window
	LastStep        string
	LatestSummary   string // truncated to <= 120 runes per C34
}

// RenderThreadStatusCard renders a bilingual thread status card.
func RenderThreadStatusCard(locale Locale, links DeepLinkConfig, d ThreadStatusCardData) (Card, error) {
	if d.IsPrivate {
		return Card{}, ErrPrivateThread
	}
	loc := NormalizeLocale(string(locale))
	statusKey, tmpl := threadStatusMeta(d.Status)
	statusWord := msg(loc, statusKey)

	waitText := strings.TrimSpace(d.WaitReason)
	switch waitText {
	case "exclusive_window":
		waitText = msg(loc, "thread.wait.exclusiveWindow",
			"start", d.WindowStart, "end", d.WindowEnd, "countdown", d.WindowCountdown)
	case "heavy_window":
		waitText = msg(loc, "thread.wait.heavyWindow",
			"start", d.WindowStart, "end", d.WindowEnd, "countdown", d.WindowCountdown)
	}

	queueText := ""
	if d.QueuePosition > 0 {
		if d.QueueETA != "" {
			queueText = msg(loc, "thread.wait.queuePosition",
				"pos", strconv.Itoa(d.QueuePosition), "eta", d.QueueETA)
		} else {
			queueText = msg(loc, "thread.wait.queuePosNoEta",
				"pos", strconv.Itoa(d.QueuePosition))
		}
	}

	routeText := ""
	if d.Route != "" {
		routeText = formatRouteLabel(loc, d.Route, d.WindowStart, d.WindowEnd)
	}

	fields := [][2]string{
		{msg(loc, "thread.field.status"), statusWord},
		{msg(loc, "thread.field.actor"), d.ActiveActor},
		{msg(loc, "thread.field.queuePos"), queueText},
		{msg(loc, "thread.field.route"), routeText},
		{msg(loc, "thread.field.lastStep"), d.LastStep},
	}
	elems := []map[string]any{fieldsElement(fields)}
	if waitText != "" {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**: %s", msg(loc, "thread.field.waitReason"), waitText)))
	}
	if summary := truncateRunes(d.LatestSummary, 120); summary != "" {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**: %s", msg(loc, "thread.field.summary"), summary)))
	}
	elems = append(elems, actionElement(
		urlButton(msg(loc, "common.openInGuildHall"), "default",
			links.multiURL("thread/"+d.ThreadID, "app/thread/"+d.ThreadID)),
	))
	title := msg(loc, "thread.card.title", "title", d.Title)
	return newCard(tmpl, title, elems, loc), nil
}

func threadStatusMeta(status string) (key, template string) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running":
		return "thread.status.running", "blue"
	case "queued":
		return "thread.status.queued", "wathet"
	case "waiting_build":
		return "thread.status.waitingBuild", "orange"
	case "waiting_approval":
		return "thread.status.waitingApprove", "orange"
	case "waiting_window":
		return "thread.status.waitingWindow", "yellow"
	case "interrupted":
		return "thread.status.interrupted", "orange"
	case "done":
		return "thread.status.done", "green"
	case "failed":
		return "thread.status.failed", "red"
	default:
		return "thread.status.running", "blue"
	}
}

// ---------------- 2. Run Card ----------------

// RunCardData populates a run status card (work order, automation, reporter, or executor run).
type RunCardData struct {
	RunID    string
	Kind     string
	State    string // running | waiting | done | failed | cancelled
	Backend  string
	Model    string
	Actor    string
	Duration time.Duration
	Step     string
	Summary  string
}

// RenderRunCard renders a bilingual run status card.
func RenderRunCard(locale Locale, links DeepLinkConfig, d RunCardData) Card {
	loc := NormalizeLocale(string(locale))
	tmpl := "blue"
	switch strings.ToLower(d.State) {
	case "done", "passed", "succeeded":
		tmpl = "green"
	case "failed":
		tmpl = "red"
	case "waiting", "interrupted":
		tmpl = "orange"
	case "cancelled":
		tmpl = "grey"
	}
	fields := [][2]string{
		{msg(loc, "run.field.id"), d.RunID},
		{msg(loc, "run.field.state"), d.State},
		{msg(loc, "run.field.backend"), d.Backend},
		{msg(loc, "run.field.model"), d.Model},
		{msg(loc, "run.field.actor"), d.Actor},
		{msg(loc, "run.field.duration"), formatDurationShort(d.Duration)},
		{msg(loc, "run.field.step"), d.Step},
	}
	elems := []map[string]any{fieldsElement(fields)}
	if s := strings.TrimSpace(d.Summary); s != "" {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**: %s", msg(loc, "run.field.summary"), s)))
	}
	elems = append(elems, actionElement(
		urlButton(msg(loc, "common.openInGuildHall"), "default",
			links.multiURL("run/"+d.RunID, "app/run/"+d.RunID)),
	))
	title := msg(loc, "run.card.title", "kind", d.Kind)
	return newCard(tmpl, title, elems, loc)
}

// ---------------- 3. Approvals Waiting Card (Red-line: Feishu Only) ----------------

// ApprovalWaitingCardData populates a red-line approval waiting card (§0.2 item 13, WP-110).
// Red-line actions are approved ONLY by executive holders in Feishu; Guild Hall never shows an Approve button.
type ApprovalWaitingCardData struct {
	ApprovalID        string
	ThreadID          string
	Category          string
	ApproverRole      string // "executive" (default) or "release_manager"
	RequesterName     string
	Summary           string
	State             string // pending | approved | rejected | cancelled | expired
	Deadline          time.Time
	FeishuApprovalURL string
}

// RenderApprovalWaitingCard renders a bilingual red-line approval waiting card with "Open in Feishu".
func RenderApprovalWaitingCard(locale Locale, links DeepLinkConfig, d ApprovalWaitingCardData) Card {
	loc := NormalizeLocale(string(locale))
	state := strings.ToLower(strings.TrimSpace(d.State))
	if state == "" {
		state = "pending"
	}
	stateWord := msg(loc, "approval.state."+state)
	tmpl := "orange"
	title := msg(loc, "approval.card.title", "category", d.Category)
	if state != "pending" {
		title = msg(loc, "approval.card.resolvedTitle", "state", stateWord, "category", d.Category)
		switch state {
		case "approved":
			tmpl = "green"
		case "rejected":
			tmpl = "red"
		default:
			tmpl = "grey"
		}
	}

	roleLabel := msg(loc, "approval.role.executive")
	if strings.EqualFold(d.ApproverRole, "release_manager") {
		roleLabel = msg(loc, "approval.role.releaseManager")
	}

	fields := [][2]string{
		{msg(loc, "approval.field.category"), d.Category},
		{msg(loc, "approval.field.state"), stateWord},
		{msg(loc, "approval.field.approvers"), roleLabel},
		{msg(loc, "approval.field.requester"), d.RequesterName},
		{msg(loc, "approval.field.deadline"), FormatDateTime(loc, d.Deadline)},
	}
	elems := []map[string]any{fieldsElement(fields)}
	if s := strings.TrimSpace(d.Summary); s != "" {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**: %s", msg(loc, "approval.field.summary"), s)))
	}
	elems = append(elems, mdElement(msg(loc, "approval.note.feishuOnly")))

	var buttons []map[string]any
	if feishuURL := strings.TrimSpace(d.FeishuApprovalURL); feishuURL != "" {
		buttons = append(buttons, urlButton(msg(loc, "common.openInFeishu"), "primary", map[string]any{
			"url":         feishuURL,
			"pc_url":      feishuURL,
			"ios_url":     feishuURL,
			"android_url": feishuURL,
		}))
	}
	nativeTarget := "approval/" + d.ApprovalID
	h5Target := "app/approval/" + d.ApprovalID
	if d.ThreadID != "" {
		nativeTarget = "thread/" + d.ThreadID
		h5Target = "app/thread/" + d.ThreadID
	}
	buttons = append(buttons, urlButton(msg(loc, "common.openInGuildHall"), "default",
		links.multiURL(nativeTarget, h5Target)))
	elems = append(elems, actionElement(buttons...))

	return newCard(tmpl, title, elems, loc)
}

// ---------------- 4. Release Sign-Off Card (R6: "Sign off release" / "签核发布") ----------------

// ReleaseSignOffCardData populates a release sign-off notice card (R6, §0.2 item 13, C34).
// Always labelled "Sign off release" / "签核发布" and NEVER "Approve".
type ReleaseSignOffCardData struct {
	RequestID       string
	ThreadID        string
	AppKey          string
	Version         string
	BuildNumber     int64
	Kind            string // release | upload
	State           string // held | signed_off | declined | expired
	RequiredSigners int
	Signers         []string
	DecidedBy       string
	DecidedAt       time.Time
	Deadline        time.Time
}

// RenderReleaseSignOffCard renders a bilingual release sign-off notice card opening Guild Hall.
func RenderReleaseSignOffCard(locale Locale, links DeepLinkConfig, d ReleaseSignOffCardData) Card {
	loc := NormalizeLocale(string(locale))
	state := strings.ToLower(strings.TrimSpace(d.State))
	if state == "" {
		state = "held"
	}
	var stateText, tmpl string
	switch state {
	case "signed_off":
		stateText = msg(loc, "signoff.state.signedOff", "name", d.DecidedBy, "time", FormatDateTime(loc, d.DecidedAt))
		tmpl = "green"
	case "declined":
		stateText = msg(loc, "signoff.state.declined", "name", d.DecidedBy, "time", FormatDateTime(loc, d.DecidedAt))
		tmpl = "red"
	case "expired":
		stateText = msg(loc, "signoff.state.expired")
		tmpl = "grey"
	default:
		stateText = msg(loc, "signoff.state.held")
		tmpl = "indigo"
	}

	reqSigners := d.RequiredSigners
	if reqSigners <= 0 {
		reqSigners = 1
	}
	signerLine := fmt.Sprintf("%d/%d", len(d.Signers), reqSigners)
	if len(d.Signers) > 0 {
		signerLine += " (" + strings.Join(d.Signers, ", ") + ")"
	}
	fields := [][2]string{
		{msg(loc, "signoff.field.app"), d.AppKey},
		{msg(loc, "signoff.field.version"), d.Version},
		{msg(loc, "signoff.field.build"), strconv.FormatInt(d.BuildNumber, 10)},
		{msg(loc, "signoff.field.kind"), d.Kind},
		{msg(loc, "signoff.field.signers"), signerLine},
		{msg(loc, "signoff.field.deadline"), FormatDateTime(loc, d.Deadline)},
	}
	elems := []map[string]any{
		fieldsElement(fields),
		mdElement(fmt.Sprintf("**%s**: %s", msg(loc, "signoff.field.state"), stateText)),
	}
	nativeTarget := fmt.Sprintf("thread/%s/signoff/%s", d.ThreadID, d.RequestID)
	h5Target := fmt.Sprintf("app/thread/%s/signoff/%s", d.ThreadID, d.RequestID)
	// Per C34 & R6: single place to decide inside Guild Hall (H5 inside Feishu / native app),
	// labelled "Sign off release" / "签核发布", never "Approve".
	elems = append(elems, actionElement(
		urlButton(msg(loc, "signoff.action"), "primary", links.multiURL(nativeTarget, h5Target)),
		urlButton(msg(loc, "common.openInGuildHall"), "default", links.multiURL("thread/"+d.ThreadID, "app/thread/"+d.ThreadID)),
	))
	title := msg(loc, "signoff.card.title", "app", d.AppKey, "version", d.Version)
	return newCard(tmpl, title, elems, loc)
}

// ---------------- 5. Build Result Card ----------------

// BuildResultCardData populates a build result card (WP-110, C34, R17, R42, R45).
type BuildResultCardData struct {
	JobID           string
	ProjectName     string
	Kind            string // compile | test | ui-test | package | release | upload | windows
	Result          string // passed | failed | cancelled | interrupted
	Duration        time.Duration
	TestsPassed     int
	TestsFailed     int
	HasTests        bool
	Route           string // hub | node:<name> | cloud:<runner> | window
	WindowStart     string // configured window start when Route == "window"
	WindowEnd       string // configured window end when Route == "window"
	SigningSummary  string // e.g. "guild-hall · App Store · devinfo abc1234"
	WindowsProvider string // "", "none" -> Unsigned, "self_signed_test" -> Test-signed, internal only
}

// RenderBuildResultCard renders a bilingual build result card including routing and signing label.
func RenderBuildResultCard(locale Locale, links DeepLinkConfig, d BuildResultCardData) Card {
	loc := NormalizeLocale(string(locale))
	res := strings.ToLower(strings.TrimSpace(d.Result))
	if res == "" {
		res = "passed"
	}
	tmpl := "green"
	switch res {
	case "failed":
		tmpl = "red"
	case "cancelled":
		tmpl = "grey"
	case "interrupted":
		tmpl = "orange"
	}
	resultWord := msg(loc, "build.result."+res)

	signingText := ""
	switch {
	case strings.TrimSpace(d.SigningSummary) != "":
		signingText = msg(loc, "build.signedWith", "summary", d.SigningSummary)
	case strings.EqualFold(strings.TrimSpace(d.WindowsProvider), "none"):
		signingText = msg(loc, "build.windows.unsigned")
	case strings.EqualFold(strings.TrimSpace(d.WindowsProvider), "self_signed_test"):
		signingText = msg(loc, "build.windows.testSigned")
	}

	testsText := ""
	if d.HasTests || d.TestsPassed > 0 || d.TestsFailed > 0 {
		testsText = msg(loc, "build.tests.counts",
			"passed", strconv.Itoa(d.TestsPassed),
			"failed", strconv.Itoa(d.TestsFailed))
	}

	fields := [][2]string{
		{msg(loc, "build.field.job"), d.JobID},
		{msg(loc, "build.field.project"), d.ProjectName},
		{msg(loc, "build.field.duration"), formatDurationShort(d.Duration)},
		{msg(loc, "build.field.tests"), testsText},
		{msg(loc, "build.field.route"), formatRouteLabel(loc, d.Route, d.WindowStart, d.WindowEnd)},
		{msg(loc, "build.field.signing"), signingText},
	}
	elems := []map[string]any{
		fieldsElement(fields),
		actionElement(
			urlButton(msg(loc, "common.openInGuildHall"), "default",
				links.multiURL("build/"+d.JobID, "app/build/"+d.JobID)),
		),
	}
	title := msg(loc, "build.card.title", "result", resultWord, "kind", d.Kind)
	return newCard(tmpl, title, elems, loc)
}

// ---------------- 6. Morning Brief Card ----------------

// BriefCardData populates a P23 morning brief card (no private threads).
type BriefCardData struct {
	Date           string
	ActiveProjects int
	LiveThreads    int
	WaitingItems   []string
	Highlights     []string
}

// RenderBriefCard renders a bilingual morning brief card.
func RenderBriefCard(locale Locale, links DeepLinkConfig, d BriefCardData) Card {
	loc := NormalizeLocale(string(locale))
	elems := []map[string]any{
		mdElement(fmt.Sprintf("**%s**: %s",
			msg(loc, "brief.field.active"),
			msg(loc, "brief.active.counts",
				"projects", strconv.Itoa(d.ActiveProjects),
				"threads", strconv.Itoa(d.LiveThreads)))),
	}
	if len(d.Highlights) > 0 {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**\n- %s",
			msg(loc, "brief.field.summary"), strings.Join(d.Highlights, "\n- "))))
	}
	if len(d.WaitingItems) > 0 {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**\n- %s",
			msg(loc, "brief.field.waiting"), strings.Join(d.WaitingItems, "\n- "))))
	}
	elems = append(elems, actionElement(
		urlButton(msg(loc, "common.openInGuildHall"), "default",
			links.multiURL("brief/"+d.Date, "app/brief/"+d.Date)),
	))
	title := msg(loc, "brief.card.title", "date", d.Date)
	return newCard("blue", title, elems, loc)
}

// ---------------- 7. Report Card ----------------

// ReportCardData populates a daily (18:00), weekly (Friday), or stage archive report card.
type ReportCardData struct {
	ReportID     string
	Kind         string // daily | weekly | stage
	Scope        string
	Period       string
	Summary      string
	MetricsLines []string
	FeishuDocURL string
}

// RenderReportCard renders a bilingual report card.
func RenderReportCard(locale Locale, links DeepLinkConfig, d ReportCardData) Card {
	loc := NormalizeLocale(string(locale))
	kindKey := "report.kind.daily"
	switch strings.ToLower(strings.TrimSpace(d.Kind)) {
	case "weekly":
		kindKey = "report.kind.weekly"
	case "stage", "stage_archive":
		kindKey = "report.kind.stage"
	}
	elems := []map[string]any{
		mdElement(fmt.Sprintf("**%s**\n%s", msg(loc, "report.field.summary"), d.Summary)),
	}
	if len(d.MetricsLines) > 0 {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**\n- %s",
			msg(loc, "report.field.metrics"), strings.Join(d.MetricsLines, "\n- "))))
	}
	var buttons []map[string]any
	if docURL := strings.TrimSpace(d.FeishuDocURL); docURL != "" {
		buttons = append(buttons, urlButton(msg(loc, "report.openDoc"), "primary", map[string]any{
			"url":         docURL,
			"pc_url":      docURL,
			"ios_url":     docURL,
			"android_url": docURL,
		}))
	}
	buttons = append(buttons, urlButton(msg(loc, "common.openInGuildHall"), "default",
		links.multiURL("report/"+d.ReportID, "app/report/"+d.ReportID)))
	elems = append(elems, actionElement(buttons...))
	title := msg(loc, "report.card.title", "kind", msg(loc, kindKey), "scope", d.Scope, "period", d.Period)
	return newCard("wathet", title, elems, loc)
}

// ---------------- 8. Interrupted Card ----------------

// InterruptedCardData populates a post-crash/restart interrupted thread card (C34).
// NEVER carries a Continue button (decisions happen in Guild Hall).
type InterruptedCardData struct {
	ThreadID           string
	Title              string
	RestartedAt        time.Time
	ConfirmedSideKinds []string
	UncertainSideKinds []string
}

// RenderInterruptedCard renders a bilingual interrupted-thread card.
func RenderInterruptedCard(locale Locale, links DeepLinkConfig, d InterruptedCardData) Card {
	loc := NormalizeLocale(string(locale))
	elems := []map[string]any{
		mdElement(msg(loc, "interrupted.card.body", "time", FormatClockTime(d.RestartedAt))),
	}
	if len(d.ConfirmedSideKinds) > 0 {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**: %s",
			msg(loc, "interrupted.field.confirmed"), strings.Join(d.ConfirmedSideKinds, ", "))))
	}
	if len(d.UncertainSideKinds) > 0 {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**: %s",
			msg(loc, "interrupted.field.uncertain"), strings.Join(d.UncertainSideKinds, ", "))))
	}
	elems = append(elems, actionElement(
		urlButton(msg(loc, "common.openInGuildHall"), "default",
			links.multiURL("thread/"+d.ThreadID, "app/thread/"+d.ThreadID)),
	))
	title := msg(loc, "interrupted.card.title", "title", d.Title)
	return newCard("orange", title, elems, loc)
}

// ---------------- 9. Expiry Notice Card ----------------

// ExpiryNoticeCardData populates a signing credential expiry card (PROP-A2, §21.9).
// Never contains credential material or secret paths.
type ExpiryNoticeCardData struct {
	ItemKind      string // e.g. "Apple Distribution Certificate", "Provisioning Profile"
	AppKey        string
	ExpiresAt     time.Time
	DaysRemaining int // <= 0 means expired
}

// RenderExpiryNoticeCard renders a bilingual signing credential expiry notice card.
func RenderExpiryNoticeCard(locale Locale, links DeepLinkConfig, d ExpiryNoticeCardData) Card {
	loc := NormalizeLocale(string(locale))
	tmpl := "blue"
	title := msg(loc, "expiry.card.title", "app", d.AppKey)
	remText := msg(loc, "expiry.remaining.days", "days", strconv.Itoa(d.DaysRemaining))
	switch {
	case d.DaysRemaining <= 0:
		tmpl = "red"
		title = msg(loc, "expiry.card.expiredTitle", "app", d.AppKey)
		remText = msg(loc, "expiry.remaining.expired")
	case d.DaysRemaining <= 7:
		tmpl = "red"
	case d.DaysRemaining <= 14:
		tmpl = "orange"
	}
	fields := [][2]string{
		{msg(loc, "expiry.field.item"), d.ItemKind},
		{msg(loc, "expiry.field.app"), d.AppKey},
		{msg(loc, "expiry.field.expiresAt"), FormatDateTime(loc, d.ExpiresAt)},
		{msg(loc, "expiry.field.remaining"), remText},
	}
	elems := []map[string]any{
		fieldsElement(fields),
		mdElement(msg(loc, "expiry.note.action")),
		actionElement(
			urlButton(msg(loc, "common.openInGuildHall"), "default",
				links.multiURL("admin/signing", "app/admin/signing")),
		),
	}
	return newCard(tmpl, title, elems, loc)
}

// ---------------- 10. V6-3 Member Invite Card ----------------

// InviteCardData populates a V6-3 provisioning invite card (C25, C34, §13).
type InviteCardData struct {
	AdminName string
	Roles     []string
	Projects  []string
	Resent    bool // when true, renders the replaced "Invite resent" state for the old card
}

// RenderInviteCard renders a bilingual member invite card (or updated "Invite resent" state).
func RenderInviteCard(locale Locale, links DeepLinkConfig, d InviteCardData) Card {
	loc := NormalizeLocale(string(locale))
	if d.Resent {
		elems := []map[string]any{
			mdElement(msg(loc, "invite.card.resentTitle")),
		}
		return newCard("grey", msg(loc, "invite.card.resentTitle"), elems, loc)
	}
	rolesText := msg(loc, "common.none")
	if len(d.Roles) > 0 {
		rolesText = strings.Join(d.Roles, ", ")
	}
	projectsText := msg(loc, "common.none")
	if len(d.Projects) > 0 {
		projectsText = strings.Join(d.Projects, ", ")
	}
	elems := []map[string]any{
		mdElement(msg(loc, "invite.card.body")),
		fieldsElement([][2]string{
			{msg(loc, "invite.field.roles"), rolesText},
			{msg(loc, "invite.field.projects"), projectsText},
		}),
	}
	buttons := []map[string]any{
		urlButton(msg(loc, "invite.button.open"), "primary",
			links.multiURL("signin", "app/signin")),
	}
	if appsURL := strings.TrimSpace(links.AppsDownloadURL); appsURL != "" {
		buttons = append(buttons, urlButton(msg(loc, "invite.button.apps"), "default", map[string]any{
			"url":         appsURL,
			"pc_url":      appsURL,
			"ios_url":     appsURL,
			"android_url": appsURL,
		}))
	} else {
		buttons = append(buttons, urlButton(msg(loc, "invite.button.apps"), "default",
			links.multiURL("download", "download")))
	}
	buttons = append(buttons, urlButton(msg(loc, "invite.button.privacy"), "default",
		links.multiURL("privacy", "app/privacy")))
	elems = append(elems, actionElement(buttons...))

	title := msg(loc, "invite.card.title", "admin", d.AdminName)
	return newCard("indigo", title, elems, loc)
}

// ---------------- 11. V6-3 Ownership Transfer Card ----------------

// OwnershipTransferCardData populates a V6-3 ownership transfer notice card (C34, §13).
type OwnershipTransferCardData struct {
	TransferID string
	FromName   string
	ExpiresAt  time.Time
}

// RenderOwnershipTransferCard renders a bilingual ownership transfer notice card.
func RenderOwnershipTransferCard(locale Locale, links DeepLinkConfig, d OwnershipTransferCardData) Card {
	loc := NormalizeLocale(string(locale))
	elems := []map[string]any{
		mdElement(msg(loc, "transfer.card.body", "from", d.FromName)),
		fieldsElement([][2]string{
			{msg(loc, "transfer.field.expires"), FormatDateTime(loc, d.ExpiresAt)},
		}),
		actionElement(
			urlButton(msg(loc, "common.openInGuildHall"), "primary",
				links.multiURL("admin/ownership/"+d.TransferID, "app/admin/ownership/"+d.TransferID)),
		),
	}
	return newCard("orange", msg(loc, "transfer.card.title"), elems, loc)
}

// ---------------- 12. V6-1 Two-Person Action Notice Card ----------------

// TwoPersonCardData populates a V6-1 two-person confirmation request card (R30, §13).
type TwoPersonCardData struct {
	RequestID     string
	Action        string
	Target        string
	InitiatorName string
	RequiredRole  string
	ExpiresAt     time.Time
}

// RenderTwoPersonCard renders a bilingual two-person confirmation notice card (confirmed on desktop).
func RenderTwoPersonCard(locale Locale, links DeepLinkConfig, d TwoPersonCardData) Card {
	loc := NormalizeLocale(string(locale))
	elems := []map[string]any{
		mdElement(msg(loc, "twoperson.card.body", "initiator", d.InitiatorName)),
		fieldsElement([][2]string{
			{msg(loc, "twoperson.field.action"), d.Action},
			{msg(loc, "twoperson.field.target"), d.Target},
			{msg(loc, "twoperson.field.role"), d.RequiredRole},
			{msg(loc, "twoperson.field.expires"), FormatDateTime(loc, d.ExpiresAt)},
		}),
		actionElement(
			urlButton(msg(loc, "common.openInGuildHall"), "primary",
				links.multiURL("admin/twoperson/"+d.RequestID, "app/admin/twoperson/"+d.RequestID)),
		),
	}
	title := msg(loc, "twoperson.card.title", "action", d.Action)
	return newCard("orange", title, elems, loc)
}

// ---------------- 13. V6-1 Solo-Mode Delay Notice Card ----------------

// SoloDelayCardData populates a V6-1 solo-mode 10-minute delay notice card (R30, §13).
type SoloDelayCardData struct {
	RequestID     string
	Action        string
	Target        string
	InitiatorName string
	State         string // pending_delay | executed | cancelled
	ExecutesAt    time.Time
}

// RenderSoloDelayCard renders a bilingual solo-mode delay notice card.
func RenderSoloDelayCard(locale Locale, links DeepLinkConfig, d SoloDelayCardData) Card {
	loc := NormalizeLocale(string(locale))
	var body, tmpl string
	execStr := FormatDateTime(loc, d.ExecutesAt)
	switch strings.ToLower(strings.TrimSpace(d.State)) {
	case "executed":
		body = msg(loc, "solo.card.bodyExecuted", "action", d.Action, "target", d.Target, "execAt", execStr)
		tmpl = "green"
	case "cancelled":
		body = msg(loc, "solo.card.bodyCancelled", "action", d.Action, "target", d.Target)
		tmpl = "grey"
	default:
		body = msg(loc, "solo.card.bodyPending",
			"initiator", d.InitiatorName, "action", d.Action, "target", d.Target, "execAt", execStr)
		tmpl = "yellow"
	}
	elems := []map[string]any{
		mdElement(body),
		actionElement(
			urlButton(msg(loc, "common.openInGuildHall"), "default",
				links.multiURL("admin/twoperson/"+d.RequestID, "app/admin/twoperson/"+d.RequestID)),
		),
	}
	title := msg(loc, "solo.card.title", "action", d.Action)
	return newCard(tmpl, title, elems, loc)
}

// ---------------- 14. V6-2 On-Duty Notice Card ----------------

// OnDutyCardData populates an on-duty rotation/handoff/gap notice card (C25, C34, §13).
type OnDutyCardData struct {
	NoticeType   string // start | end | changed | gap
	SlotKind     string // primary | backup
	Start        time.Time
	End          time.Time
	OpenAlerts   int
	NextAssignee string
	NextSlots    string
}

// RenderOnDutyCard renders a bilingual on-duty notice card.
func RenderOnDutyCard(locale Locale, links DeepLinkConfig, d OnDutyCardData) Card {
	loc := NormalizeLocale(string(locale))
	kindWord := msg(loc, "onduty.kind.primary")
	if strings.EqualFold(d.SlotKind, "backup") {
		kindWord = msg(loc, "onduty.kind.backup")
	}
	tmpl := "blue"
	var body string
	switch strings.ToLower(strings.TrimSpace(d.NoticeType)) {
	case "end":
		body = msg(loc, "onduty.body.end",
			"count", strconv.Itoa(d.OpenAlerts), "name", d.NextAssignee)
		tmpl = "grey"
	case "changed":
		body = msg(loc, "onduty.body.changed", "slots", d.NextSlots)
		tmpl = "wathet"
	case "gap":
		body = msg(loc, "onduty.body.gap",
			"start", FormatDateTime(loc, d.Start), "end", FormatDateTime(loc, d.End))
		tmpl = "orange"
	default:
		body = msg(loc, "onduty.body.start",
			"kind", kindWord,
			"start", FormatDateTime(loc, d.Start),
			"end", FormatDateTime(loc, d.End),
			"count", strconv.Itoa(d.OpenAlerts))
	}
	elems := []map[string]any{
		mdElement(body),
		actionElement(
			urlButton(msg(loc, "onduty.button.openInbox"), "primary",
				links.multiURL("admin/alerts", "app/admin/alerts")),
		),
	}
	return newCard(tmpl, msg(loc, "onduty.card.title"), elems, loc)
}

// ---------------- 15. V6-3 Handover Notice Card ----------------

// HandoverCardData populates a handover notification card (C34).
type HandoverCardData struct {
	HandoverID string
	FromName   string
	ItemCount  int
	Items      []string
}

// RenderHandoverCard renders a bilingual handover notice card.
func RenderHandoverCard(locale Locale, links DeepLinkConfig, d HandoverCardData) Card {
	loc := NormalizeLocale(string(locale))
	elems := []map[string]any{
		mdElement(msg(loc, "handover.card.body",
			"from", d.FromName, "count", strconv.Itoa(d.ItemCount))),
	}
	if len(d.Items) > 0 {
		elems = append(elems, mdElement(fmt.Sprintf("**%s**\n- %s",
			msg(loc, "handover.field.summary"), strings.Join(d.Items, "\n- "))))
	}
	elems = append(elems, actionElement(
		urlButton(msg(loc, "common.openInGuildHall"), "primary",
			links.multiURL("admin/handovers/"+d.HandoverID, "app/admin/handovers/"+d.HandoverID)),
	))
	return newCard("indigo", msg(loc, "handover.card.title"), elems, loc)
}

// ---------------- 16. V6-7 Privacy Notice Updated Card ----------------

// PrivacyNoticeCardData populates a privacy-notice update DM card (C34).
// NEVER includes an acknowledge button (acknowledgement happens only inside Guild Hall).
type PrivacyNoticeCardData struct {
	Version int
	Summary string
}

// RenderPrivacyNoticeCard renders a bilingual privacy notice card with "Read now".
func RenderPrivacyNoticeCard(locale Locale, links DeepLinkConfig, d PrivacyNoticeCardData) Card {
	loc := NormalizeLocale(string(locale))
	elems := []map[string]any{
		mdElement(d.Summary),
		mdElement(msg(loc, "privacy.note.inAppOnly")),
		actionElement(
			urlButton(msg(loc, "privacy.button.read"), "primary",
				links.multiURL("privacy", "app/privacy")),
		),
	}
	title := msg(loc, "privacy.card.title", "version", strconv.Itoa(d.Version))
	return newCard("blue", title, elems, loc)
}

// ---------------- 17. V6-2 Alert Card (`alert.card`, WP-182) ----------------

// AlertCardData populates a V6 `alert.card` sent to on-duty primary / backup / admins (WP-110, WP-182, R32, C25, C34).
type AlertCardData struct {
	AlertID        string
	Kind           string // §3.14 kind, e.g. "hub_memory_pressure", "node_offline"
	Severity       string // warning | critical | info
	Subject        string
	Source         string
	FirstSeen      time.Time
	LastSeen       time.Time
	Count          int
	RoutedToName   string // empty => "All admins"
	AckedByID      string
	AckedByName    string
	AckedAt        time.Time
	ResolvedBy     string
	ResolvedByName string
	ResolvedAt     time.Time
}

// RenderAlertCard renders a bilingual V6 `alert.card`:
//   - Open: carries interactive "Acknowledge" / "确认" (`value: {action: "alert.ack", alert_id}`)
//     and URL button "Open in Guild Hall" / "在 Guild Hall 中打开".
//   - Acknowledged: removes Acknowledge button and shows "Acknowledged by {name} at {time}".
//   - Resolved: removes Acknowledge button and shows "Resolved by {name} at {time}".
func RenderAlertCard(locale Locale, links DeepLinkConfig, d AlertCardData) Card {
	loc := NormalizeLocale(string(locale))
	sev := strings.ToLower(strings.TrimSpace(d.Severity))
	if sev == "" {
		sev = "warning"
	}
	sevWord := msg(loc, "alert.severity."+sev)
	kindWord := localizeAlertKind(loc, d.Kind)

	tmpl := "orange"
	switch {
	case d.ResolvedBy != "":
		tmpl = "grey"
	case d.AckedByID != "" || d.AckedByName != "":
		tmpl = "green"
	case sev == "critical":
		tmpl = "red"
	case sev == "info":
		tmpl = "blue"
	}

	count := d.Count
	if count < 1 {
		count = 1
	}
	countText := strconv.Itoa(count)
	if count > 1 {
		countText = msg(loc, "alert.count.detail", "n", strconv.Itoa(count))
	}
	routed := strings.TrimSpace(d.RoutedToName)
	if routed == "" {
		routed = msg(loc, "alert.routed.allAdmins")
	}
	lastSeen := d.LastSeen
	if lastSeen.IsZero() {
		lastSeen = d.FirstSeen
	}

	fields := [][2]string{
		{msg(loc, "alert.field.kind"), kindWord},
		{msg(loc, "alert.field.severity"), sevWord},
		{msg(loc, "alert.field.subject"), d.Subject},
		{msg(loc, "alert.field.source"), d.Source},
		{msg(loc, "alert.field.firstSeen"), FormatDateTime(loc, d.FirstSeen)},
		{msg(loc, "alert.field.lastSeen"), FormatDateTime(loc, lastSeen)},
		{msg(loc, "alert.field.count"), countText},
		{msg(loc, "alert.field.routedTo"), routed},
	}
	elems := []map[string]any{fieldsElement(fields)}

	openBtn := urlButton(msg(loc, "alert.button.open"), "default",
		links.multiURL("alert/"+d.AlertID, "app/alert/"+d.AlertID))

	switch {
	case d.ResolvedBy != "":
		who := d.ResolvedByName
		if who == "" {
			who = d.ResolvedBy
		}
		elems = append(elems,
			mdElement(msg(loc, "alert.status.resolved", "name", who, "time", FormatDateTime(loc, d.ResolvedAt))),
			actionElement(openBtn),
		)
	case d.AckedByID != "" || d.AckedByName != "":
		who := d.AckedByName
		if who == "" {
			who = d.AckedByID
		}
		elems = append(elems,
			mdElement(msg(loc, "alert.status.acked", "name", who, "time", FormatDateTime(loc, d.AckedAt))),
			actionElement(openBtn),
		)
	default:
		ackBtn := callbackButton(msg(loc, "alert.button.ack"), "primary", map[string]any{
			"action":   "alert.ack",
			"alert_id": d.AlertID,
		})
		elems = append(elems, actionElement(ackBtn, openBtn))
	}

	title := msg(loc, "alert.card.title", "severity", sevWord, "kind", kindWord)
	return newCard(tmpl, title, elems, loc)
}
