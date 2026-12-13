package releasegate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func repoTokensPath(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	p := filepath.Clean(filepath.Join(wd, "..", "..", "..", "design", "tokens.json"))
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("expected design/tokens.json at %q: %v", p, err)
	}
	return p
}

// TestWP516Acceptance_UploadWaitsUntilChecklistComplete verifies WP-516 acceptance:
// an upload job is held with reason `checklist_incomplete` while bilingual screenshots
// (`en` + `zh-Hans`), VoiceOver/TalkBack/Narrator human sign-offs, or >=4.5:1 contrast
// check remain incomplete; once all required items are signed off, upload proceeds.
func TestWP516Acceptance_UploadWaitsUntilChecklistComplete(t *testing.T) {
	pages := []string{"P01", "P02", "P05", "P18", "P19"}
	chk := NewChecklist("rel_01TEST", "guild-hall", "1.4.0", pages, nil)

	// Non-upload jobs (e.g. ui-test screenshot generation or release archive) are NOT blocked.
	for _, kind := range []string{"compile", "test", "ui-test", "package", "release"} {
		dec, err := EvaluateUploadGate(kind, chk)
		if err != nil || !dec.Allowed {
			t.Fatalf("non-upload job %q should not be blocked: dec=%+v err=%v", kind, dec, err)
		}
	}

	// Step 1: Empty checklist -> upload MUST wait with reason `checklist_incomplete`.
	dec, err := EvaluateUploadGate("upload", chk)
	if !errors.Is(err, ErrChecklistIncomplete) {
		t.Fatalf("expected ErrChecklistIncomplete on empty checklist, got %v", err)
	}
	var ge *GateError
	if !errors.As(err, &ge) || ge.Reason() != WireErrorReason {
		t.Fatalf("expected GateError with reason %q, got %v", WireErrorReason, err)
	}
	if dec.Allowed || dec.JobState != "Held" || dec.WaitReason != WireErrorReason {
		t.Fatalf("unexpected held decision: %+v", dec)
	}

	// R22 check: zh-CN must be rejected; zh-Hans is required.
	if err := chk.RecordScreenshot(ScreenshotEvidence{
		PageID:      "P01",
		Locale:      "zh-CN",
		ArtifactRef: "blob://shot-p01-zhcn.png",
	}); err == nil {
		t.Fatalf("expected zh-CN locale to be rejected per R22")
	}

	// Step 2: Capture only `en` screenshots -> still incomplete (missing zh-Hans, AT, contrast).
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	for _, p := range pages {
		if err := chk.RecordScreenshot(ScreenshotEvidence{
			PageID:      p,
			Locale:      LocaleEN,
			Platform:    "macos",
			ArtifactRef: "blob://shots/" + p + "-en.png",
			JobID:       "job_uitest_1",
			CapturedAt:  now,
		}); err != nil {
			t.Fatalf("RecordScreenshot %s en: %v", p, err)
		}
	}
	if dec, err := EvaluateUploadGate("upload", chk); !errors.Is(err, ErrChecklistIncomplete) || dec.Allowed {
		t.Fatalf("expected upload held when zh-Hans screenshots are missing: dec=%+v err=%v", dec, err)
	}

	// Step 3: Add `zh-Hans` screenshots for every page -> still held (missing AT + contrast).
	for _, p := range pages {
		if err := chk.RecordScreenshot(ScreenshotEvidence{
			PageID:      p,
			Locale:      LocaleZhHans,
			Platform:    "macos",
			ArtifactRef: "blob://shots/" + p + "-zh-Hans.png",
			JobID:       "job_uitest_2",
			CapturedAt:  now,
		}); err != nil {
			t.Fatalf("RecordScreenshot %s zh-Hans: %v", p, err)
		}
	}
	if dec, err := EvaluateUploadGate("upload", chk); !errors.Is(err, ErrChecklistIncomplete) || dec.Allowed {
		t.Fatalf("expected upload held before AT sign-offs and contrast check: dec=%+v err=%v", dec, err)
	}

	// Agent cannot sign off assistive technology pass.
	if err := chk.SignOffScreenReader(ScreenReaderSignOff{
		Tool:        ScreenReaderVoiceOver,
		Passed:      true,
		SignedOffBy: "agent:hermes",
		SignedOffAt: now,
	}); err == nil {
		t.Fatalf("expected agent AT sign-off to be rejected")
	}

	// Step 4: Sign off VoiceOver & TalkBack, leave Narrator pending -> still held.
	for _, sr := range []ScreenReader{ScreenReaderVoiceOver, ScreenReaderTalkBack} {
		if err := chk.SignOffScreenReader(ScreenReaderSignOff{
			Tool:        sr,
			Passed:      true,
			SignedOffBy: "mem_qa_01",
			SignedOffAt: now,
		}); err != nil {
			t.Fatalf("SignOffScreenReader %s: %v", sr, err)
		}
	}
	if dec, err := EvaluateUploadGate("upload", chk); !errors.Is(err, ErrChecklistIncomplete) || dec.Allowed {
		t.Fatalf("expected upload held with Narrator unsigned: dec=%+v err=%v", dec, err)
	}

	// Step 5: Sign off Narrator -> still held until contrast check runs.
	if err := chk.SignOffScreenReader(ScreenReaderSignOff{
		Tool:        ScreenReaderNarrator,
		Platform:    "windows",
		Passed:      true,
		SignedOffBy: "mem_qa_02",
		SignedOffAt: now,
	}); err != nil {
		t.Fatalf("SignOffScreenReader narrator: %v", err)
	}
	if dec, err := EvaluateUploadGate("upload", chk); !errors.Is(err, ErrChecklistIncomplete) || dec.Allowed {
		t.Fatalf("expected upload held before contrast check: dec=%+v err=%v", dec, err)
	}

	// Step 6: Run real WCAG 2.1 >= 4.5:1 contrast check against repo design/tokens.json.
	contrastRep, err := CheckTokensContrastFile(repoTokensPath(t), MinWCAGNormalTextContrast)
	if err != nil {
		t.Fatalf("CheckTokensContrastFile: %v", err)
	}
	if !contrastRep.Passed {
		t.Fatalf("repo design/tokens.json failed >=4.5:1 contrast check: min=%.2f failures=%+v", contrastRep.MinRatio, contrastRep.Failures)
	}
	if err := chk.RecordContrastReport(contrastRep); err != nil {
		t.Fatalf("RecordContrastReport: %v", err)
	}

	// Step 7: All items complete & signed off -> upload proceeds!
	dec, err = EvaluateUploadGate("upload", chk)
	if err != nil {
		t.Fatalf("expected upload to proceed after full sign-off, got err: %v", err)
	}
	if !dec.Allowed || dec.JobState != "Ready" || dec.WaitReason != "" {
		t.Fatalf("unexpected ready decision: %+v", dec)
	}

	card := RenderReleaseCardSection(chk)
	if !strings.Contains(card, "`READY`") || !strings.Contains(card, "10/10 captured") {
		t.Fatalf("unexpected release card section:\n%s", card)
	}
}

func TestContrastFailureBlocksUpload(t *testing.T) {
	badTokens := []byte(`{
  "colors": {
    "light": {
      "text": { "primary": "#999999" },
      "surface": { "primary": "#FFFFFF" }
    }
  }
}`)
	rep, err := CheckTokensContrast(badTokens, MinWCAGNormalTextContrast)
	if err != nil {
		t.Fatalf("CheckTokensContrast: %v", err)
	}
	if rep.Passed || len(rep.Failures) != 1 || rep.MinRatio >= 4.5 {
		t.Fatalf("expected low-contrast pair to fail: %+v", rep)
	}

	chk := NewChecklist("rel_bad", "guild-hall", "1.4.0", []string{"P01"}, []ScreenReader{ScreenReaderVoiceOver})
	_ = chk.RecordScreenshot(ScreenshotEvidence{PageID: "P01", Locale: LocaleEN, ArtifactRef: "a"})
	_ = chk.RecordScreenshot(ScreenshotEvidence{PageID: "P01", Locale: LocaleZhHans, ArtifactRef: "b"})
	_ = chk.SignOffScreenReader(ScreenReaderSignOff{Tool: ScreenReaderVoiceOver, Passed: true, SignedOffBy: "mem_1"})
	_ = chk.RecordContrastReport(rep)

	if dec, err := EvaluateUploadGate("upload", chk); !errors.Is(err, ErrChecklistIncomplete) || dec.Allowed {
		t.Fatalf("expected failing contrast check to hold upload: dec=%+v err=%v", dec, err)
	}
}
