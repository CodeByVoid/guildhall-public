package automation

// BuiltinTemplates returns the curated automation templates served by AutomationService.ListTemplates
// (contracts/proto/guildhall/v1/automation.proto, WP-302).
func BuiltinTemplates() []AutomationTemplate {
	return []AutomationTemplate{
		{
			ID:             "tpl_daily_standup_digest",
			NameKey:        "automation.template.dailyStandup.name",
			DescriptionKey: "automation.template.dailyStandup.description",
			DefinitionJSON: `{
  "description": "Summarize shared project daily log and open board items every workday morning.",
  "triggers": [
    {"kind": "schedule", "cadence": "workdays", "hour": 8, "minute": 30, "timezone": "hub_local"}
  ],
  "steps": [
    {
      "id": "summarize",
      "name": "Draft morning digest",
      "kind": "hermes",
      "profile": "reporter",
      "prompt": "Summarize yesterday's shared project commits, merged PRs, and blocked board cards.",
      "data_class": "internal"
    }
  ],
  "tags": ["daily", "digest", "reporter"]
}`,
		},
		{
			ID:             "tpl_pr_review_and_test",
			NameKey:        "automation.template.prReviewTest.name",
			DescriptionKey: "automation.template.prReviewTest.description",
			DefinitionJSON: `{
  "description": "Run tests via the build queue and draft a review checklist whenever a pull request opens.",
  "triggers": [
    {"kind": "pr_event", "event_type": "pr.opened", "branch": "gh/*"}
  ],
  "steps": [
    {
      "id": "run_tests",
      "name": "Run project tests",
      "kind": "build",
      "build_kind": "test",
      "cmd": "go test ./...",
      "priority": "normal"
    },
    {
      "id": "review_notes",
      "name": "Draft review checklist",
      "kind": "hermes",
      "profile": "coordinator",
      "prompt": "Prepare a concise code review checklist for PR {{source_ref}} on branch {{branch}}. Build result: {{step.run_tests.output}}",
      "data_class": "internal"
    }
  ],
  "tags": ["pr", "ci", "review"]
}`,
		},
		{
			ID:             "tpl_nightly_build_health",
			NameKey:        "automation.template.nightlyBuild.name",
			DescriptionKey: "automation.template.nightlyBuild.description",
			DefinitionJSON: `{
  "description": "Run nightly compilation and test verification through the hub build queue.",
  "triggers": [
    {"kind": "schedule", "cron": "0 22 * * 1-5", "timezone": "hub_local"}
  ],
  "steps": [
    {
      "id": "compile",
      "name": "Compile project",
      "kind": "build",
      "build_kind": "compile",
      "cmd": "make build",
      "priority": "background"
    },
    {
      "id": "summary",
      "name": "Summarize nightly health",
      "kind": "hermes",
      "profile": "reporter",
      "prompt": "Summarize nightly compile status: {{step.compile.output}}",
      "data_class": "internal"
    }
  ],
  "tags": ["nightly", "build", "ci"]
}`,
		},
		{
			ID:             "tpl_meeting_notes_proposals",
			NameKey:        "automation.template.meetingNotes.name",
			DescriptionKey: "automation.template.meetingNotes.description",
			DefinitionJSON: `{
  "description": "Extract pending backlog and action-item proposals from Feishu meeting minutes for human approval (P8).",
  "triggers": [
    {"kind": "feishu_event", "event_type": "feishu.minutes.ready"}
  ],
  "steps": [
    {
      "id": "extract_proposals",
      "name": "Extract meeting proposals",
      "kind": "meeting_notes",
      "profile": "reporter",
      "prompt": "Extract actionable backlog items, follow-up threads, and decisions from the meeting notes as JSON proposals.",
      "data_class": "internal"
    }
  ],
  "tags": ["p8", "meeting-notes", "feishu", "backlog"]
}`,
		},
		{
			ID:             "tpl_release_readiness_check",
			NameKey:        "automation.template.releaseReadiness.name",
			DescriptionKey: "automation.template.releaseReadiness.description",
			DefinitionJSON: `{
  "description": "Verify build health and produce a draft release-readiness summary on demand.",
  "triggers": [
    {"kind": "manual"}
  ],
  "steps": [
    {
      "id": "verify_build",
      "name": "Verify test suite",
      "kind": "build",
      "build_kind": "test",
      "cmd": "make test",
      "priority": "normal"
    },
    {
      "id": "draft_checklist",
      "name": "Draft release readiness summary",
      "kind": "hermes",
      "profile": "reporter",
      "prompt": "Draft a release readiness checklist based on test verification output: {{step.verify_build.output}}",
      "data_class": "internal"
    }
  ],
  "tags": ["release", "manual", "checklist"]
}`,
		},
	}
}
