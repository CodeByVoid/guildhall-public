package relay

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// PolicyKeyMergeSameSender is the v6 policy key governing same-sender queued message merging
// (Master Plan Part 20 C3 [V6], R49, Q16, Dev Plan §22 WP-198). Default: false.
const PolicyKeyMergeSameSender = policy.KeyMergeSameSender

// MergeQueuePolicy describes the effective state of `turn.queue.merge_same_sender` for the hub
// and (optionally) a specific thread.
type MergeQueuePolicy struct {
	Key               string `json:"key"`
	HubEnabled        bool   `json:"hub_enabled"`
	ThreadOverrideOff bool   `json:"thread_override_off"`
	Effective         bool   `json:"effective"`
	Version           int64  `json:"version"`
}

// GetMergeSameSenderPolicy returns the hub policy value and effective merge behavior for threadID.
// When threadID is empty, Effective equals HubEnabled.
func (s *Service) GetMergeSameSenderPolicy(ctx context.Context, threadID string) MergeQueuePolicy {
	hubOn := s.policy.MergeSameSender(ctx)
	ver := s.policy.CurrentVersion().Version
	for _, st := range s.policy.GetPolicyKeys(ctx) {
		if st.Key == PolicyKeyMergeSameSender && st.Version > 0 {
			ver = st.Version
			break
		}
	}
	overrideOff := false
	if tid := strings.TrimSpace(threadID); tid != "" {
		s.qMu.RLock()
		if ov, has := s.mergeOverrides[tid]; has && !ov {
			overrideOff = true
		}
		s.qMu.RUnlock()
	}
	return MergeQueuePolicy{
		Key:               PolicyKeyMergeSameSender,
		HubEnabled:        hubOn,
		ThreadOverrideOff: overrideOff,
		Effective:         hubOn && !overrideOff,
		Version:           ver,
	}
}

// SetMergeSameSenderPolicy updates the hub-wide `turn.queue.merge_same_sender` policy key (WP-198).
// Requires an active admin or super_admin (`policy.settings` permission), enforces optimistic
// concurrency via expectedVersion (0 uses the current policy version), and atomically records a
// `policy.updated` audit entry containing old_value and new_value.
func (s *Service) SetMergeSameSenderPolicy(ctx context.Context, actorID string, enabled bool, expectedVersion int64) (policy.PolicyKeyState, error) {
	actor, err := s.loadActor(ctx, actorID)
	if err != nil {
		return policy.PolicyKeyState{}, err
	}
	dec := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "policy.settings",
		Target: policy.Target{Scope: policy.ScopeAll},
	})
	if dec.Effect == policy.EffectDeny {
		return policy.PolicyKeyState{}, decisionToError(dec)
	}

	expVer := expectedVersion
	if expVer == 0 {
		expVer = s.policy.CurrentVersion().Version
	}
	state, err := s.policy.UpdatePolicyKey(ctx, policy.UpdatePolicyKeyInput{
		ActorID:         actor.MemberID,
		Key:             PolicyKeyMergeSameSender,
		ValueJSON:       strconv.FormatBool(enabled),
		ExpectedVersion: expVer,
	})
	if err != nil {
		return policy.PolicyKeyState{}, policyErrToRelayError(err)
	}
	return state, nil
}

// PreviewNextTurnBatch returns a non-mutating preview of the next message batch that
// ClaimQueuedBatch would start for threadID under the current `turn.queue.merge_same_sender`
// policy (1 head message when off; longest contiguous same-sender run at head when on).
func (s *Service) PreviewNextTurnBatch(ctx context.Context, threadID string) (TurnBatch, bool, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return TurnBatch{}, false, errInvalidArgument("thread_id is required")
	}

	var (
		tr     threadRow
		found  bool
		queued []messageRow
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		tr, found, qerr = queryThreadByID(ctx, r, threadID)
		if qerr != nil || !found {
			return qerr
		}
		queued, qerr = queryQueuedMessages(ctx, r, threadID)
		return qerr
	})
	if err != nil {
		return TurnBatch{}, false, err
	}
	if !found {
		return TurnBatch{}, false, errNotFound("thread")
	}
	if isInterruptedStatus(tr.status) || isArchivedStatus(tr.status) || len(queued) == 0 {
		return TurnBatch{}, false, nil
	}
	head := queued[0]
	if head.meta.RedLine {
		return TurnBatch{}, false, nil
	}

	claimed := selectQueuedBatch(queued, s.MergeSameSenderEffective(ctx, threadID), s.cfg.MergeMaxMessages, s.cfg.MaxTextBytes)
	remaining := queued[len(claimed):]
	seqs := make([]int64, 0, len(claimed))
	protoMsgs := make([]*v1.Message, 0, len(claimed))
	texts := make([]string, 0, len(claimed))
	var combinedAtts []*v1.Attachment
	for i := range claimed {
		seqs = append(seqs, claimed[i].seq)
		protoMsgs = append(protoMsgs, claimed[i].toProto())
		if claimed[i].text != "" {
			texts = append(texts, claimed[i].text)
		}
		combinedAtts = append(combinedAtts, attachmentsToProto(claimed[i].meta.Attachments)...)
	}
	var hint string
	if !s.cfg.DisableConflict {
		hint = buildConflictHint(claimed[0].senderID, remaining)
	}
	return TurnBatch{
		ThreadID:          threadID,
		InitiatorID:       head.senderID,
		Messages:          protoMsgs,
		MergedMessageSeqs: seqs,
		CombinedText:      strings.Join(texts, "\n\n"),
		Attachments:       combinedAtts,
		ConflictHint:      hint,
		RemainingQueued:   len(remaining),
	}, true, nil
}

// CompleteTurnAndOfferNext marks messages belonging to completedTurnID as `answered` (leaving each
// individual message row and seq intact in the timeline) and, if queued messages remain in threadID,
// offers the next head message/batch to TurnScheduler after commit (WP-198).
func (s *Service) CompleteTurnAndOfferNext(ctx context.Context, threadID, completedTurnID string) (OfferResult, error) {
	threadID = strings.TrimSpace(threadID)
	completedTurnID = strings.TrimSpace(completedTurnID)
	if threadID == "" || completedTurnID == "" {
		return OfferResult{}, errInvalidArgument("thread_id and completed_turn_id are required")
	}

	var (
		hasNext      bool
		nextHeadID   string
		nextHeadSeq  int64
		queuedCount  int
		conflictHint string
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		tr, found, err := queryThreadByID(ctx, w, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE message
			SET state = 'answered'
			WHERE thread_id = ? AND turn_id = ? AND LOWER(state) = 'in_turn'`,
			threadID, completedTurnID,
		); err != nil {
			return fmt.Errorf("relay: mark turn %s messages answered: %w", completedTurnID, err)
		}

		queued, err := queryQueuedMessages(ctx, w, threadID)
		if err != nil {
			return err
		}
		queuedCount = len(queued)
		entries := entriesFromMessages(queued)
		tid := threadID
		w.AfterCommit(func() {
			s.setQueueEntries(tid, entries)
		})

		if !isInterruptedStatus(tr.status) && !isArchivedStatus(tr.status) && len(queued) > 0 && !queued[0].meta.RedLine {
			hasNext = true
			nextHeadID = queued[0].id
			nextHeadSeq = queued[0].seq
			if !s.cfg.DisableConflict {
				conflictHint, _, _ = conflictHintForEntries(entries)
			}
		}
		return nil
	})
	if err != nil {
		return OfferResult{}, err
	}

	if !hasNext || s.turns == nil {
		return OfferResult{}, nil
	}
	res, err := s.turns.Offer(ctx, OfferRequest{
		ThreadID:         threadID,
		TriggerMessageID: nextHeadID,
		TriggerSeq:       nextHeadSeq,
		QueuedCount:      queuedCount,
		ConflictHint:     conflictHint,
	})
	if err != nil {
		return OfferResult{}, fmt.Errorf("relay: offer next queued batch: %w", err)
	}
	return res, nil
}

// selectQueuedBatch picks the head message or, when mergeOn is true, the longest contiguous run of
// same-sender queued messages at the head bounded by maxMessages and maxTextBytes, stopping before
// any different sender or red-line message.
func selectQueuedBatch(queued []messageRow, mergeOn bool, maxMessages, maxTextBytes int) []messageRow {
	if len(queued) == 0 {
		return nil
	}
	head := queued[0]
	claimed := []messageRow{head}
	if !mergeOn {
		return claimed
	}
	combinedLen := len(head.text)
	for _, m := range queued[1:] {
		if m.senderID != head.senderID || m.meta.RedLine {
			break
		}
		if len(claimed) >= maxMessages {
			break
		}
		nextLen := combinedLen + 2 + len(m.text)
		if nextLen > maxTextBytes {
			break
		}
		claimed = append(claimed, m)
		combinedLen = nextLen
	}
	return claimed
}
