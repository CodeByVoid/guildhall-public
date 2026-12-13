package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const maxFeishuDocExcerptBytes = 256 * 1024

// ExportToFeishuDoc queues a stage archive export to a Feishu cloud document strictly through
// `internal/outbox` (`outbox.KindFeishuDocCreate`), scrubbed through `feishu.OutputFilter`,
// and strictly excluding private threads (D2).
func (s *Service) ExportToFeishuDoc(ctx context.Context, in ExportToFeishuDocInput) (ExportToFeishuDocResult, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	stageName := NormalizeStageName(in.Stage)
	if projectID == "" || stageName == "" {
		return ExportToFeishuDocResult{}, newError(ErrInvalidArgument, "project_id and stage are required", nil)
	}
	if err := s.requireProjectContributor(ctx, in.ActorID, projectID); err != nil {
		return ExportToFeishuDocResult{}, err
	}
	if s.outbox == nil {
		return ExportToFeishuDocResult{}, newError(ErrOutboxUnavailable, "outbox engine is required to export a stage to Feishu Doc", nil)
	}
	if err := s.ensureProjectStages(ctx, projectID); err != nil {
		return ExportToFeishuDocResult{}, err
	}

	stg, err := s.loadStage(ctx, projectID, stageName)
	if err != nil {
		return ExportToFeishuDocResult{}, err
	}

	var snap *StageSnapshot
	if stg.SnapshotID != "" {
		if loaded, serr := s.loadSnapshot(ctx, stg.SnapshotID); serr == nil {
			snap = &loaded
		}
	}

	pctx, err := collectNonPrivateStageContext(ctx, s.store, s.filter, projectID)
	if err != nil {
		return ExportToFeishuDocResult{}, err
	}

	docs := make([]ManifestDocument, 0, len(stg.Documents))
	docExcerpts := make(map[string]string, len(stg.Documents))
	for _, d := range stg.Documents {
		md := ManifestDocument{
			ID:          d.ID,
			Name:        d.Name,
			Required:    d.Required,
			WaivedBy:    d.WaivedBy,
			WaiveReason: s.filter.FilterText(d.WaiveReason),
		}
		if d.Blob != nil && d.Blob.SHA256 != "" {
			md.SHA256 = d.Blob.SHA256
			md.SizeBytes = d.Blob.SizeBytes
			md.ArchivePath = "documents/" + d.Name
			if excerpt, ok := s.loadScrubbedTextDocument(ctx, d.Blob.SHA256); ok {
				docExcerpts[d.Name] = excerpt
			}
		}
		docs = append(docs, md)
	}

	nowMs := s.now().UTC().UnixMilli()
	projectTitle := pctx.ProjectName
	if strings.TrimSpace(projectTitle) == "" {
		projectTitle = projectID
	}
	title := s.filter.FilterText(fmt.Sprintf("%s — %s Stage Archive", projectTitle, stageName))
	markdown := s.filter.FilterText(renderFeishuExportMarkdown(
		projectID, projectTitle, stg, snap, docs, docExcerpts, pctx, nowMs,
	))

	payload := FeishuDocExportPayload{
		ExportKind:  "stage_archive",
		ProjectID:   projectID,
		ProjectName: s.filter.FilterText(projectTitle),
		Stage:       stageName,
		StageState:  string(stg.State),
		FolderToken: strings.TrimSpace(in.FolderToken),
		Title:       title,
		Markdown:    markdown,
		Documents:   docs,
		Decisions:   pctx.Decisions,
		Links:       pctx.Links,
		ExportedAt:  nowMs,
	}
	if snap != nil {
		payload.SnapshotID = snap.ID
		payload.SnapshotSHA = snap.Tar.SHA256
		payload.ArchiveCommit = snap.ArchiveCommit
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return ExportToFeishuDocResult{}, fmt.Errorf("archive: marshal feishu doc export payload: %w", err)
	}

	target := "doc:export:" + projectID
	if payload.FolderToken != "" {
		target = "folder:" + payload.FolderToken
	}

	idemKey := ""
	if k := strings.TrimSpace(in.IdempotencyKey); k != "" {
		idemKey = fmt.Sprintf("archive:feishu_doc:%s:%s:%s", projectID, StageSlug(stageName), k)
	}

	var sideEffectID string
	var duplicateHit bool
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		se, perr := s.outbox.Plan(ctx, w, outbox.PlanRequest{
			OriginKind:  "stage_archive_export",
			OriginID:    projectID + ":" + stageName,
			InitiatorID: in.ActorID,
			Kind:        outbox.KindFeishuDocCreate,
			Target:      target,
			IdemKey:     idemKey,
			Payload:     payloadBytes,
		})
		if errors.Is(perr, outbox.ErrDuplicateIdemKey) {
			sideEffectID = se.ID
			duplicateHit = true
			return nil
		}
		if perr != nil {
			return fmt.Errorf("archive: plan feishu doc export outbox intent: %w", perr)
		}
		sideEffectID = se.ID

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditFeishuDocExported,
			Target: projectID + ":" + stageName,
			Details: map[string]any{
				"project_id":     projectID,
				"stage":          stageName,
				"side_effect_id": sideEffectID,
				"snapshot_id":    payload.SnapshotID,
				"document_count": len(docs),
			},
		}); err != nil {
			return err
		}

		return appendProjectJSONEvent(ctx, w, projectID, EventFeishuDocExported, map[string]any{
			"project_id":     projectID,
			"stage":          stageName,
			"side_effect_id": sideEffectID,
		})
	})
	if err != nil {
		return ExportToFeishuDocResult{}, err
	}

	if !duplicateHit {
		s.recordAuditNonTx(ctx, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditFeishuDocExported,
			Target: projectID + ":" + stageName,
			Details: map[string]any{
				"project_id":     projectID,
				"stage":          stageName,
				"side_effect_id": sideEffectID,
				"snapshot_id":    payload.SnapshotID,
			},
		})
	}

	return ExportToFeishuDocResult{SideEffectID: sideEffectID}, nil
}

func (s *Service) executeFeishuDocCreate(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	if s.feishuExporter == nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: errors.New("archive: feishu doc exporter not configured")}
	}
	var payload FeishuDocExportPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("archive: decode feishu doc export payload: %w", err)}
	}
	// Defense-in-depth scrub before leaving the hub.
	payload.Title = s.filter.FilterText(payload.Title)
	payload.Markdown = s.filter.FilterText(payload.Markdown)
	payload.ProjectName = s.filter.FilterText(payload.ProjectName)

	docURL, err := s.feishuExporter.CreateFeishuDoc(ctx, payload, req.IdempotencyKey)
	if err != nil {
		return outbox.ExecResult{}, err
	}
	return outbox.ExecResult{Summary: "doc_url:" + strings.TrimSpace(docURL)}, nil
}

func (s *Service) loadScrubbedTextDocument(ctx context.Context, digest string) (string, bool) {
	f, meta, err := s.blobs.OpenFile(ctx, digest)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	if meta.Size > maxFeishuDocExcerptBytes {
		limited, rerr := io.ReadAll(io.LimitReader(f, maxFeishuDocExcerptBytes))
		if rerr != nil || !utf8.Valid(limited) {
			return "", false
		}
		return s.filter.FilterText(string(limited)) + "\n\n_(truncated)_", true
	}
	raw, rerr := io.ReadAll(f)
	if rerr != nil || !utf8.Valid(raw) {
		return "", false
	}
	return s.filter.FilterText(string(raw)), true
}

func renderFeishuExportMarkdown(
	projectID, projectName string,
	stg Stage,
	snap *StageSnapshot,
	docs []ManifestDocument,
	docExcerpts map[string]string,
	pctx nonPrivateProjectContext,
	exportedAtMs int64,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s — %s Stage Archive\n\n", projectName, stg.Stage)
	fmt.Fprintf(&b, "- **Project**: `%s`\n", projectID)
	fmt.Fprintf(&b, "- **Stage**: %s (%s)\n", stg.Stage, stg.State)
	fmt.Fprintf(&b, "- **Exported At**: %s\n", time.UnixMilli(exportedAtMs).UTC().Format(time.RFC3339))
	if snap != nil {
		fmt.Fprintf(&b, "- **Snapshot ID**: `%s`\n", snap.ID)
		fmt.Fprintf(&b, "- **Snapshot SHA-256**: `%s`\n", snap.Tar.SHA256)
		if snap.ArchiveCommit != "" {
			fmt.Fprintf(&b, "- **Archive Commit**: `%s`\n", snap.ArchiveCommit)
		}
	}

	b.WriteString("\n## Documents\n\n")
	if len(docs) == 0 {
		b.WriteString("No documents.\n")
	} else {
		for _, d := range docs {
			switch {
			case d.SHA256 != "":
				fmt.Fprintf(&b, "### %s\n\n- SHA-256: `%s` (%d bytes)\n\n", d.Name, d.SHA256, d.SizeBytes)
				if body, ok := docExcerpts[d.Name]; ok && strings.TrimSpace(body) != "" {
					b.WriteString(strings.TrimSpace(body))
					b.WriteString("\n\n")
				}
			case d.WaivedBy != "":
				fmt.Fprintf(&b, "- **%s**: Waived by `%s` (%s)\n", d.Name, d.WaivedBy, d.WaiveReason)
			default:
				fmt.Fprintf(&b, "- **%s**: Pending\n", d.Name)
			}
		}
	}

	b.WriteString("\n## Decisions\n\n")
	if len(pctx.Decisions) == 0 {
		b.WriteString("No shared-thread decisions recorded.\n")
	} else {
		for _, d := range pctx.Decisions {
			fmt.Fprintf(&b, "- %s", d.What)
			if d.Why != "" {
				fmt.Fprintf(&b, " — %s", d.Why)
			}
			b.WriteString("\n")
		}
	}

	b.WriteString("\n## Links & Pull Requests\n\n")
	if len(pctx.Links) == 0 {
		b.WriteString("None.\n")
	} else {
		for _, l := range pctx.Links {
			if l.Kind == "pr" {
				fmt.Fprintf(&b, "- PR #%d (`%s`) — %s\n", l.PRNumber, l.RepositoryID, l.State)
			} else {
				fmt.Fprintf(&b, "- Repository `%s`: %s\n", l.RepositoryID, l.RemoteURL)
			}
		}
	}

	return b.String()
}
