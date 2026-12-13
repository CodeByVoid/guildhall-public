package releasecut

import (
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
)

// BuildReleaseChecklistCard builds a bilingual Feishu interactive release checklist card
// (Master Plan Part 23.1, Dev Plan §22.8 WP-501 step 3, R22).
// Pure function: never sends network requests or alerts.
func BuildReleaseChecklistCard(locale feishu.Locale, rec ReleaseRecord) map[string]any {
	loc := feishu.NormalizeLocale(string(locale))

	var title, subtitle, checklistHdr, jobsHdr string
	if loc == feishu.LocaleZhHans {
		title = fmt.Sprintf("发布检查清单 · %s %s (%s)", rec.AppKey, rec.Version, rec.Channel)
		subtitle = fmt.Sprintf("标签：`%s` · 平台任务数：%d", rec.Tag, len(rec.Jobs))
		checklistHdr = "**发布前检查项**"
		jobsHdr = "**各平台发布任务**"
	} else {
		title = fmt.Sprintf("Release checklist · %s %s (%s)", rec.AppKey, rec.Version, rec.Channel)
		subtitle = fmt.Sprintf("Tag: `%s` · Platform jobs: %d", rec.Tag, len(rec.Jobs))
		checklistHdr = "**Pre-release checklist**"
		jobsHdr = "**Platform release jobs**"
	}

	var checkLines []string
	allDone := true
	for _, item := range rec.Checklist {
		mark := "[ ]"
		if item.Done {
			mark = "[x]"
		} else {
			allDone = false
		}
		label := item.LabelEN
		if loc == feishu.LocaleZhHans {
			label = item.LabelZH
		}
		if item.Detail != "" {
			checkLines = append(checkLines, fmt.Sprintf("- %s %s — %s", mark, label, item.Detail))
		} else {
			checkLines = append(checkLines, fmt.Sprintf("- %s %s", mark, label))
		}
	}

	var jobLines []string
	for _, j := range rec.Jobs {
		jobLines = append(jobLines, fmt.Sprintf("- `%s` · v%s (%d) · track `%s` · job `%s`",
			j.Platform, j.MarketingVersion, j.BuildNumber, j.StoreTrack, j.JobID))
	}

	templateColor := "blue"
	if allDone {
		templateColor = "green"
	}

	elements := []any{
		map[string]any{
			"tag":     "markdown",
			"content": subtitle,
		},
		map[string]any{
			"tag":     "markdown",
			"content": checklistHdr + "\n" + strings.Join(checkLines, "\n"),
		},
		map[string]any{
			"tag":     "markdown",
			"content": jobsHdr + "\n" + strings.Join(jobLines, "\n"),
		},
	}

	return map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"template": templateColor,
			"title": map[string]any{
				"tag":     "plain_text",
				"content": title,
			},
		},
		"body": map[string]any{
			"elements": elements,
		},
		"metadata": map[string]any{
			"release_id": rec.ID,
			"app_key":    rec.AppKey,
			"version":    rec.Version,
			"channel":    string(rec.Channel),
			"tag":        rec.Tag,
			"locale":     string(loc),
		},
	}
}
