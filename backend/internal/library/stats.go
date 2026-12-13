package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// GetPromptStats implements LibraryService.GetPromptStats (P12): returns the prompt item, its
// success rate, and recent shared thread IDs where it was used.
//
// D2 privacy invariant:
//   - If promptItemID references a private thread message, only its creator may read it
//     (every other role, owner and super_admin included, receives permission_denied/private_thread).
//   - recent_thread_ids NEVER includes any private thread ID.
func (s *Service) GetPromptStats(ctx context.Context, actorID, promptItemID string) (PromptStats, error) {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return PromptStats{}, err
	}
	promptItemID = strings.TrimSpace(promptItemID)
	if promptItemID == "" {
		return PromptStats{}, newError(ErrInvalidArgument, "prompt_item_id is required", nil)
	}

	// First check if promptItemID is a standalone library template (`message_id = ''`).
	if tpl, _, terr := s.loadTemplate(ctx, promptItemID); terr == nil {
		if err := s.authorizeTemplateRead(ctx, actor, tpl.ScopeKind, tpl.ScopeID); err != nil {
			return PromptStats{}, err
		}
		pID := ""
		if tpl.ScopeKind == ScopeKindProject {
			pID = tpl.ScopeID
		}
		sharedThreads, serr := s.filterSharedThreadIDs(ctx, tpl.RecentThreadIDs)
		if serr != nil {
			return PromptStats{}, serr
		}
		return PromptStats{
			Prompt: PromptItem{
				ID:           tpl.ID,
				ProjectID:    pID,
				MessageID:    "",
				Text:         tpl.Body,
				StarredBy:    tpl.StarredBy,
				ReuseCount:   tpl.ReuseCount,
				SuccessCount: tpl.SuccessCount,
			},
			SuccessRate:     computeSuccessRate(tpl.ReuseCount, tpl.SuccessCount),
			RecentThreadIDs: sharedThreads,
		}, nil
	} else if !errors.Is(terr, ErrNotFound) {
		return PromptStats{}, terr
	}

	// Otherwise load starred message prompt_item (strict D2 check enforced inside!).
	sp, err := s.loadStarredPromptAuthorized(ctx, actor, promptItemID)
	if err != nil {
		return PromptStats{}, err
	}

	// Collect recent SHARED thread IDs where this prompt text or message appeared (never private!).
	var recentThreads []string
	err = s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT DISTINCT th.id, COALESCE(th.updated_at, 0)
			FROM message m
			INNER JOIN thread th ON th.id = m.thread_id
			WHERE th.visibility = 'shared'
			  AND (m.id = ? OR (m.kind = 'prompt' AND m.text = ? AND (? = '' OR th.project_id = ?)))
			ORDER BY COALESCE(th.updated_at, 0) DESC, th.id ASC
			LIMIT 20`, sp.MessageID, sp.Text, sp.ProjectID, sp.ProjectID)
		if qerr != nil {
			return fmt.Errorf("library: query recent shared threads: %w", qerr)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var tid string
			var updatedAt int64
			if serr := rows.Scan(&tid, &updatedAt); serr != nil {
				return serr
			}
			recentThreads = append(recentThreads, tid)
		}
		return rows.Err()
	})
	if err != nil {
		return PromptStats{}, err
	}

	return PromptStats{
		Prompt:          sp,
		SuccessRate:     computeSuccessRate(sp.ReuseCount, sp.SuccessCount),
		RecentThreadIDs: recentThreads,
	}, nil
}

// QueryPromptStatistics computes P12 aggregate prompt & template analytics over SQLite ledger,
// shared thread/message/turn, usage, feedback, and prompt_item tables.
//
// Strict D2 privacy invariant (Master Plan 8.1, Part 20 C7):
//   - Every SQL query joining `thread` filters `WHERE th.visibility = 'shared'` at the source query
//     BEFORE any counting, token summing, latency calculation, or template ranking.
//   - Private thread text, private thread IDs, private turns, and private starred prompts are NEVER
//     included for ANY caller, including owner and super_admin.
func (s *Service) QueryPromptStatistics(ctx context.Context, filter PromptStatsFilter) (PromptStatistics, error) {
	actor, err := s.requireActiveActor(ctx, filter.ActorID)
	if err != nil {
		return PromptStatistics{}, err
	}
	projectID := strings.TrimSpace(filter.ProjectID)
	orgID := strings.TrimSpace(filter.OrgID)
	if projectID != "" {
		if err := s.requireProjectRead(ctx, actor, projectID); err != nil {
			return PromptStatistics{}, err
		}
	}
	topLimit := filter.TopLimit
	if topLimit <= 0 {
		topLimit = 10
	}

	out := PromptStatistics{
		ProjectID: projectID,
		OrgID:     orgID,
		ByModel:   make(map[string]ModelTokenStats),
	}

	err = s.store.Read(ctx, func(r *store.Reader) error {
		// 1. Shared prompt message count (STRICTLY th.visibility = 'shared').
		pq := `
			SELECT COUNT(*)
			FROM message m
			INNER JOIN thread th ON th.id = m.thread_id
			LEFT JOIN project pr ON pr.id = th.project_id
			WHERE th.visibility = 'shared'
			  AND LOWER(COALESCE(m.kind, '')) = 'prompt'`
		var pArgs []any
		if projectID != "" {
			pq += ` AND th.project_id = ?`
			pArgs = append(pArgs, projectID)
		}
		if orgID != "" {
			pq += ` AND pr.org_id = ?`
			pArgs = append(pArgs, orgID)
		}
		if filter.FromMs != nil {
			pq += ` AND m.created_at >= ?`
			pArgs = append(pArgs, *filter.FromMs)
		}
		if filter.ToMs != nil {
			pq += ` AND m.created_at <= ?`
			pArgs = append(pArgs, *filter.ToMs)
		}
		if qerr := r.QueryRowContext(ctx, pq, pArgs...).Scan(&out.TotalSharedPrompts); qerr != nil {
			return fmt.Errorf("library: count shared prompts: %w", qerr)
		}

		// 2. Shared turn counts, token distribution, per-model breakdown, and latency samples
		// (STRICTLY th.visibility = 'shared').
		tq := `
			SELECT COALESCE(t.state, ''), COALESCE(t.model, ''),
			       COALESCE(t.tokens_in, 0), COALESCE(t.tokens_out, 0), COALESCE(t.cost_micro, 0),
			       t.started_at, t.ended_at
			FROM turn t
			INNER JOIN thread th ON th.id = t.thread_id
			LEFT JOIN project pr ON pr.id = th.project_id
			WHERE th.visibility = 'shared'`
		var tArgs []any
		if projectID != "" {
			tq += ` AND th.project_id = ?`
			tArgs = append(tArgs, projectID)
		}
		if orgID != "" {
			tq += ` AND pr.org_id = ?`
			tArgs = append(tArgs, orgID)
		}
		if filter.FromMs != nil {
			tq += ` AND COALESCE(t.started_at, 0) >= ?`
			tArgs = append(tArgs, *filter.FromMs)
		}
		if filter.ToMs != nil {
			tq += ` AND COALESCE(t.started_at, 0) <= ?`
			tArgs = append(tArgs, *filter.ToMs)
		}
		tRows, qerr := r.QueryContext(ctx, tq, tArgs...)
		if qerr != nil {
			return fmt.Errorf("library: query shared turns: %w", qerr)
		}

		var (
			tokInSamples   []int64
			tokOutSamples  []int64
			latencySamples []int64
		)
		for tRows.Next() {
			var (
				state, model               string
				tokIn, tokOut, costMicro   int64
				startedAtNull, endedAtNull sql.NullInt64
			)
			if serr := tRows.Scan(&state, &model, &tokIn, &tokOut, &costMicro, &startedAtNull, &endedAtNull); serr != nil {
				_ = tRows.Close()
				return fmt.Errorf("library: scan shared turn: %w", serr)
			}
			out.TotalSharedTurns++
			switch strings.ToLower(strings.TrimSpace(state)) {
			case "completed", "done":
				out.CompletedTurns++
			case "failed", "error":
				out.FailedTurns++
			}
			tokInSamples = append(tokInSamples, tokIn)
			tokOutSamples = append(tokOutSamples, tokOut)
			out.Tokens.TotalIn += tokIn
			out.Tokens.TotalOut += tokOut
			out.Tokens.TotalCost += costMicro

			mKey := model
			if mKey == "" {
				mKey = "unknown"
			}
			ms := out.ByModel[mKey]
			ms.Model = mKey
			ms.Turns++
			ms.TokensIn += tokIn
			ms.TokensOut += tokOut
			ms.CostMicro += costMicro
			out.ByModel[mKey] = ms

			if startedAtNull.Valid && endedAtNull.Valid && endedAtNull.Int64 >= startedAtNull.Int64 {
				latencySamples = append(latencySamples, endedAtNull.Int64-startedAtNull.Int64)
			}
		}
		if cerr := tRows.Close(); cerr != nil {
			return cerr
		}
		if rerr := tRows.Err(); rerr != nil {
			return rerr
		}

		populateTokenDistribution(&out.Tokens, tokInSamples, tokOutSamples)
		populateLatencyStats(&out, latencySamples)

		// 3. Feedback counts strictly over shared threads (`th.visibility = 'shared'`).
		fq := `
			SELECT COALESCE(SUM(CASE WHEN f.rating > 0 THEN 1 ELSE 0 END), 0),
			       COALESCE(SUM(CASE WHEN f.rating < 0 THEN 1 ELSE 0 END), 0)
			FROM feedback f
			INNER JOIN message m ON m.id = f.message_id
			INNER JOIN thread th ON th.id = m.thread_id
			LEFT JOIN project pr ON pr.id = th.project_id
			WHERE th.visibility = 'shared'`
		var fArgs []any
		if projectID != "" {
			fq += ` AND th.project_id = ?`
			fArgs = append(fArgs, projectID)
		}
		if orgID != "" {
			fq += ` AND pr.org_id = ?`
			fArgs = append(fArgs, orgID)
		}
		if qerr := r.QueryRowContext(ctx, fq, fArgs...).Scan(&out.PositiveFeedbackCount, &out.NegativeFeedbackCount); qerr != nil {
			return fmt.Errorf("library: query shared feedback: %w", qerr)
		}

		// 4. Ledger bucket aggregate counts (prompt/turn counters only — never contains text!).
		lq := `
			SELECT COALESCE(SUM(COALESCE(lb.prompts, 0)), 0),
			       COALESCE(SUM(COALESCE(lb.turns, 0)), 0)
			FROM ledger_bucket lb`
		var lArgs []any
		if projectID != "" {
			lq += ` INNER JOIN project_member pm ON pm.member_id = lb.member_id AND pm.project_id = ?`
			lArgs = append(lArgs, projectID)
		}
		lq += ` WHERE 1=1`
		if filter.FromMs != nil {
			lq += ` AND lb.bucket_start >= ?`
			lArgs = append(lArgs, *filter.FromMs)
		}
		if filter.ToMs != nil {
			lq += ` AND lb.bucket_start <= ?`
			lArgs = append(lArgs, *filter.ToMs)
		}
		if qerr := r.QueryRowContext(ctx, lq, lArgs...).Scan(&out.LedgerPromptCount, &out.LedgerTurnCount); qerr != nil {
			return fmt.Errorf("library: query ledger_bucket: %w", qerr)
		}

		// 5. Template & shared starred prompt usage (STRICTLY excluding any private thread prompts!).
		var templateStats []TemplateUsageStat

		// 5a. Shared starred prompt_item rows (th.visibility = 'shared' ONLY).
		spq := `
			SELECT pi.id, COALESCE(pi.reuse_count, 0), COALESCE(pi.success_count, 0)
			FROM prompt_item pi
			INNER JOIN message m ON m.id = pi.message_id
			INNER JOIN thread th ON th.id = m.thread_id
			LEFT JOIN project pr ON pr.id = th.project_id
			WHERE COALESCE(pi.message_id, '') <> ''
			  AND th.visibility = 'shared'`
		var spArgs []any
		if projectID != "" {
			spq += ` AND COALESCE(NULLIF(pi.project_id, ''), th.project_id) = ?`
			spArgs = append(spArgs, projectID)
		}
		if orgID != "" {
			spq += ` AND pr.org_id = ?`
			spArgs = append(spArgs, orgID)
		}
		spRows, qerr := r.QueryContext(ctx, spq, spArgs...)
		if qerr != nil {
			return fmt.Errorf("library: query shared starred prompt stats: %w", qerr)
		}
		for spRows.Next() {
			var (
				id                       string
				reuseCount, successCount int32
			)
			if serr := spRows.Scan(&id, &reuseCount, &successCount); serr != nil {
				_ = spRows.Close()
				return serr
			}
			out.StarredPromptCount++
			out.TotalTemplateReuses += int64(reuseCount)
			out.TotalTemplateSuccess += int64(successCount)
			templateStats = append(templateStats, TemplateUsageStat{
				ID:           id,
				Name:         id,
				Kind:         "starred_prompt",
				ReuseCount:   reuseCount,
				SuccessCount: successCount,
				SuccessRate:  computeSuccessRate(reuseCount, successCount),
			})
		}
		if cerr := spRows.Close(); cerr != nil {
			return cerr
		}
		if rerr := spRows.Err(); rerr != nil {
			return rerr
		}

		// 5b. Reusable versioned templates (`message_id = ''`, never private-thread text).
		tpiRows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(starred_by, ''), COALESCE(reuse_count, 0), COALESCE(success_count, 0)
			FROM prompt_item
			WHERE COALESCE(message_id, '') = ''`)
		if qerr != nil {
			return fmt.Errorf("library: query template usage stats: %w", qerr)
		}
		for tpiRows.Next() {
			var (
				id, rawEnv               string
				reuseCount, successCount int32
			)
			if serr := tpiRows.Scan(&id, &rawEnv, &reuseCount, &successCount); serr != nil {
				_ = tpiRows.Close()
				return serr
			}
			env, ok := decodeTemplateEnvelope(rawEnv)
			if !ok || env.Deleted {
				continue
			}
			if projectID != "" {
				if env.ScopeKind == ScopeKindProject && env.ScopeID != projectID {
					continue
				}
				if env.ScopeKind == ScopeKindOrg && !s.projectBelongsToOrgSQL(ctx, r, projectID, env.ScopeID) {
					continue
				}
			}
			if orgID != "" {
				if env.ScopeKind == ScopeKindOrg && env.ScopeID != orgID {
					continue
				}
				if env.ScopeKind == ScopeKindProject && !s.projectBelongsToOrgSQL(ctx, r, env.ScopeID, orgID) {
					continue
				}
			}
			out.TotalTemplateReuses += int64(reuseCount)
			out.TotalTemplateSuccess += int64(successCount)
			templateStats = append(templateStats, TemplateUsageStat{
				ID:           id,
				Name:         env.Name,
				Kind:         env.Kind,
				Tags:         append([]string(nil), env.Tags...),
				ReuseCount:   reuseCount,
				SuccessCount: successCount,
				SuccessRate:  computeSuccessRate(reuseCount, successCount),
			})
		}
		if cerr := tpiRows.Close(); cerr != nil {
			return cerr
		}
		if rerr := tpiRows.Err(); rerr != nil {
			return rerr
		}

		sort.SliceStable(templateStats, func(i, j int) bool {
			if templateStats[i].ReuseCount != templateStats[j].ReuseCount {
				return templateStats[i].ReuseCount > templateStats[j].ReuseCount
			}
			if templateStats[i].SuccessCount != templateStats[j].SuccessCount {
				return templateStats[i].SuccessCount > templateStats[j].SuccessCount
			}
			return templateStats[i].ID < templateStats[j].ID
		})
		if len(templateStats) > topLimit {
			templateStats = templateStats[:topLimit]
		}
		out.TopTemplates = templateStats
		if out.TotalTemplateReuses > 0 {
			out.OverallSuccessRate = float64(out.TotalTemplateSuccess) / float64(out.TotalTemplateReuses)
		}
		return nil
	})
	if err != nil {
		return PromptStatistics{}, err
	}
	return out, nil
}

func (s *Service) filterSharedThreadIDs(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out []string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		for _, tid := range ids {
			tid = strings.TrimSpace(tid)
			if tid == "" {
				continue
			}
			var vis string
			qerr := r.QueryRowContext(ctx, `SELECT visibility FROM thread WHERE id = ?`, tid).Scan(&vis)
			if errors.Is(qerr, sql.ErrNoRows) {
				continue
			}
			if qerr != nil {
				return qerr
			}
			if strings.EqualFold(vis, "shared") {
				out = append(out, tid)
			}
		}
		return nil
	})
	return out, err
}

func computeSuccessRate(reuseCount, successCount int32) float64 {
	if reuseCount <= 0 {
		return 0
	}
	rate := float64(successCount) / float64(reuseCount)
	if rate > 1.0 {
		return 1.0
	}
	if rate < 0 {
		return 0
	}
	return rate
}

func populateTokenDistribution(td *TokenDistribution, inSamples, outSamples []int64) {
	n := len(inSamples)
	if n == 0 {
		return
	}
	td.SampleCount = int64(n)

	sortedIn := append([]int64(nil), inSamples...)
	sort.Slice(sortedIn, func(i, j int) bool { return sortedIn[i] < sortedIn[j] })
	td.MinIn = sortedIn[0]
	td.MaxIn = sortedIn[n-1]
	td.MeanIn = float64(td.TotalIn) / float64(n)
	td.P50In = percentileInt64(sortedIn, 50)
	td.P95In = percentileInt64(sortedIn, 95)

	sortedOut := append([]int64(nil), outSamples...)
	sort.Slice(sortedOut, func(i, j int) bool { return sortedOut[i] < sortedOut[j] })
	td.MinOut = sortedOut[0]
	td.MaxOut = sortedOut[n-1]
	td.MeanOut = float64(td.TotalOut) / float64(n)
	td.P50Out = percentileInt64(sortedOut, 50)
	td.P95Out = percentileInt64(sortedOut, 95)
}

func populateLatencyStats(stats *PromptStatistics, samples []int64) {
	n := len(samples)
	if n == 0 {
		return
	}
	stats.LatencySampleCount = int64(n)
	sorted := append([]int64(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	var sum int64
	for _, v := range sorted {
		sum += v
	}
	stats.MeanLatencyMs = float64(sum) / float64(n)
	if n%2 == 1 {
		stats.MedianLatencyMs = float64(sorted[n/2])
	} else {
		stats.MedianLatencyMs = float64(sorted[n/2-1]+sorted[n/2]) / 2.0
	}
	stats.P95LatencyMs = float64(percentileInt64(sorted, 95))
}

func percentileInt64(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	rank := int(math.Ceil((p/100.0)*float64(n))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= n {
		rank = n - 1
	}
	return sorted[rank]
}
