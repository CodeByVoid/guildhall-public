package main

import (
	"encoding/json"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func scenarioThreadBasicFlow() scenarioSpec {
	const (
		thrID = "thr_01J00000000000000000000001"
		topic = "thread:" + thrID
		prjID = "prj_01J00000000000000000000001"
		memID = "mem_01J00000000000000000000001"
		trnID = "trn_01J00000000000000000000001"
	)
	baseThread := &guildhallv1.Thread{
		Id:             thrID,
		ProjectId:      prjID,
		Visibility:     guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		CreatorId:      memID,
		Title:          "Add healthcheck endpoint",
		Status:         guildhallv1.ThreadStatus_THREAD_STATUS_IDLE,
		RepositoryId:   "rep_01J00000000000000000000001",
		Branch:         "feat/healthcheck",
		BudgetCapMicro: nil, // Unlimited by default (R50)
		LastSeq:        1,
		CreatedAt:      baseTS,
		UpdatedAt:      baseTS,
	}
	return scenarioSpec{
		name:        "01_thread_basic_flow",
		description: "Thread snapshot with Unlimited (null) budget, prompt message, turn lifecycle, reasoning, plan, tool output, file change, streaming text deltas, final text, usage, completion, comment, reaction, decision, catch-up, and rename.",
		topic:       topic,
		topicKind:   reducers.TopicThread,
		steps: []stepSpec{
			{
				comment: "Initial thread snapshot at seq 1",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: topic,
							Seq:   1,
							State: &guildhallv1.Snapshot_Thread{
								Thread: &guildhallv1.ThreadSnapshot{
									Thread: baseThread,
								},
							},
						},
					},
				},
			},
			{
				comment: "Member sends a queued prompt message",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   2,
							At:    baseTS + 1000,
							Type:  "message.added",
							Payload: &guildhallv1.Event_MessageAdded{
								MessageAdded: &guildhallv1.MessagePayload{
									By: memID,
									Message: &guildhallv1.Message{
										Id:          "msg_01J00000000000000000000001",
										ThreadId:    thrID,
										Seq:         2,
										SenderId:    memID,
										ClientMsgId: "cmsg_001",
										Kind:        guildhallv1.MessageKind_MESSAGE_KIND_PROMPT,
										Mode:        guildhallv1.MessageMode_MESSAGE_MODE_QUEUE,
										State:       guildhallv1.MessageState_MESSAGE_STATE_QUEUED,
										Text:        "Add /healthz returning 200 OK and a unit test.",
										CreatedAt:   baseTS + 1000,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent turn starts consuming the queued message",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   3,
							At:    baseTS + 2000,
							Type:  "turn.started",
							Payload: &guildhallv1.Event_TurnStarted{
								TurnStarted: &guildhallv1.TurnPayload{
									Turn: &guildhallv1.Turn{
										Id:                trnID,
										ThreadId:          thrID,
										InitiatorId:       memID,
										State:             guildhallv1.TurnState_TURN_STATE_RUNNING,
										Backend:           "hermes",
										Profile:           "coder",
										Model:             "claude-sonnet-4-5",
										Effort:            "medium",
										StartedAt:         i64(baseTS + 2000),
										MergedMessageSeqs: []int64{2},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent emits reasoning summary",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   4,
							At:    baseTS + 2500,
							Type:  "agent.reasoning.summary",
							Payload: &guildhallv1.Event_AgentReasoningSummary{
								AgentReasoningSummary: &guildhallv1.AgentText{
									TurnId: trnID,
									ItemId: "rsn_01",
									Text:   "Inspecting HTTP mux setup and existing handler tests.",
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent publishes execution plan",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   5,
							At:    baseTS + 3000,
							Type:  "agent.plan",
							Payload: &guildhallv1.Event_AgentPlan{
								AgentPlan: &guildhallv1.AgentPlan{
									TurnId: trnID,
									Steps: []*guildhallv1.PlanStep{
										{Title: "Add /healthz handler", State: "in_progress"},
										{Title: "Add unit test", State: "pending"},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent starts shell test tool call",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   6,
							At:    baseTS + 4000,
							Type:  "agent.tool.started",
							Payload: &guildhallv1.Event_AgentToolStarted{
								AgentToolStarted: &guildhallv1.AgentTool{
									TurnId:       trnID,
									CallId:       "call_01",
									Tool:         "shell",
									Title:        "Run go test",
									InputSummary: "go test ./internal/api/...",
									State:        "running",
								},
							},
						},
					},
				},
			},
			{
				comment: "Tool streams terminal output bytes",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   7,
							At:    baseTS + 4500,
							Type:  "agent.terminal.output",
							Payload: &guildhallv1.Event_AgentTerminalOutput{
								AgentTerminalOutput: &guildhallv1.AgentTerminalOutput{
									TurnId: trnID,
									CallId: "call_01",
									Data:   []byte("ok  \tgithub.com/CodeByVoid/guildhall/backend/internal/api\t0.12s\n"),
								},
							},
						},
					},
				},
			},
			{
				comment: "Tool finishes successfully",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   8,
							At:    baseTS + 5000,
							Type:  "agent.tool.ended",
							Payload: &guildhallv1.Event_AgentToolEnded{
								AgentToolEnded: &guildhallv1.AgentTool{
									TurnId:        trnID,
									CallId:        "call_01",
									OutputSummary: "1 test passed",
									State:         "succeeded",
									ExitCode:      i32(0),
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent reports modified file",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   9,
							At:    baseTS + 5500,
							Type:  "agent.file.changed",
							Payload: &guildhallv1.Event_AgentFileChanged{
								AgentFileChanged: &guildhallv1.AgentFileChanged{
									TurnId:    trnID,
									Path:      "backend/internal/api/healthz.go",
									Change:    "added",
									Additions: 24,
									Deletions: 0,
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent streams text delta 1",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   10,
							At:    baseTS + 6000,
							Type:  "agent.text.delta",
							Payload: &guildhallv1.Event_AgentTextDelta{
								AgentTextDelta: &guildhallv1.AgentText{
									TurnId: trnID,
									ItemId: "txt_01",
									Text:   "Added `/healthz` ",
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent streams text delta 2",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   11,
							At:    baseTS + 6100,
							Type:  "agent.text.delta",
							Payload: &guildhallv1.Event_AgentTextDelta{
								AgentTextDelta: &guildhallv1.AgentText{
									TurnId: trnID,
									ItemId: "txt_01",
									Text:   "and verified tests pass.",
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent finalizes text into stored message",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   12,
							At:    baseTS + 6500,
							Type:  "agent.text.final",
							Payload: &guildhallv1.Event_AgentTextFinal{
								AgentTextFinal: &guildhallv1.AgentText{
									TurnId:    trnID,
									ItemId:    "txt_01",
									Text:      "Added `/healthz` and verified tests pass.",
									MessageId: "msg_01J00000000000000000000002",
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent reports token usage and cost",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   13,
							At:    baseTS + 6800,
							Type:  "agent.usage",
							Payload: &guildhallv1.Event_AgentUsage{
								AgentUsage: &guildhallv1.AgentUsage{
									TurnId:    trnID,
									TokensIn:  1420,
									TokensOut: 310,
									CostMicro: 8400,
								},
							},
						},
					},
				},
			},
			{
				comment: "Turn completes cleanly; thread returns to IDLE",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   14,
							At:    baseTS + 7000,
							Type:  "turn.ended",
							Payload: &guildhallv1.Event_TurnEnded{
								TurnEnded: &guildhallv1.TurnPayload{
									Turn: &guildhallv1.Turn{
										Id:          trnID,
										ThreadId:    thrID,
										InitiatorId: memID,
										State:       guildhallv1.TurnState_TURN_STATE_COMPLETED,
										Backend:     "hermes",
										Profile:     "coder",
										Model:       "claude-sonnet-4-5",
										Effort:      "medium",
										StartedAt:   i64(baseTS + 2000),
										EndedAt:     i64(baseTS + 7000),
										TokensIn:    1420,
										TokensOut:   310,
										CostMicro:   8400,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Teammate adds comment, reaction, decision, catch-up card and renames thread",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   15,
									At:    baseTS + 8000,
									Type:  "comment.added",
									Payload: &guildhallv1.Event_CommentAdded{
										CommentAdded: &guildhallv1.MessagePayload{
											By: "mem_01J00000000000000000000002",
											Message: &guildhallv1.Message{
												Id:          "msg_01J00000000000000000000003",
												ThreadId:    thrID,
												Seq:         15,
												SenderId:    "mem_01J00000000000000000000002",
												ClientMsgId: "cmsg_002",
												Kind:        guildhallv1.MessageKind_MESSAGE_KIND_COMMENT,
												State:       guildhallv1.MessageState_MESSAGE_STATE_POSTED,
												Text:        "Looks clean!",
												ReplyToId:   "msg_01J00000000000000000000002",
												CreatedAt:   baseTS + 8000,
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   16,
									At:    baseTS + 8100,
									Type:  "reaction.changed",
									Payload: &guildhallv1.Event_ReactionChanged{
										ReactionChanged: &guildhallv1.ReactionChanged{
											MessageId: "msg_01J00000000000000000000002",
											Reactions: []*guildhallv1.Reaction{
												{Emoji: "thumbs_up", MemberIds: []string{"mem_01J00000000000000000000002"}},
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   17,
									At:    baseTS + 8200,
									Type:  "decision.pinned",
									Payload: &guildhallv1.Event_DecisionPinned{
										DecisionPinned: &guildhallv1.DecisionPayload{
											Decision: &guildhallv1.Decision{
												Id:        "dec_01J00000000000000000000001",
												ThreadId:  thrID,
												MessageId: "msg_01J00000000000000000000002",
												What:      "Expose /healthz on loopback only",
												Why:       "Tailscale terminates external access",
												Who:       memID,
												At:        baseTS + 8200,
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   18,
									At:    baseTS + 8300,
									Type:  "catchup.updated",
									Payload: &guildhallv1.Event_CatchupUpdated{
										CatchupUpdated: &guildhallv1.CatchUpPayload{
											Card: &guildhallv1.CatchUpCard{
												ThreadId:      thrID,
												Text:          "Implemented /healthz handler with unit test.",
												UpdatedAt:     baseTS + 8300,
												UpdatedBy:     "system",
												Version:       1,
												CoversUpToSeq: 17,
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   19,
									At:    baseTS + 8400,
									Type:  "thread.renamed",
									Payload: &guildhallv1.Event_ThreadRenamed{
										ThreadRenamed: &guildhallv1.ThreadPayload{
											Thread: &guildhallv1.Thread{
												Id:    thrID,
												Title: "Add /healthz endpoint and tests",
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func scenarioThreadSteer() scenarioSpec {
	const (
		thrID = "thr_01J00000000000000000000002"
		topic = "thread:" + thrID
		prjID = "prj_01J00000000000000000000001"
		memID = "mem_01J00000000000000000000001"
		trnID = "trn_01J00000000000000000000002"
	)
	return scenarioSpec{
		name:        "02_thread_steer",
		description: "Running turn steered mid-flight, agent question (NEEDS_INPUT) answered by prompt, exclusive_window wait detail without hardcoded clock text, and queued message edit/withdraw/queue.changed.",
		topic:       topic,
		topicKind:   reducers.TopicThread,
		steps: []stepSpec{
			{
				comment: "Snapshot with an active running turn",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: topic,
							Seq:   5,
							State: &guildhallv1.Snapshot_Thread{
								Thread: &guildhallv1.ThreadSnapshot{
									Thread: &guildhallv1.Thread{
										Id:         thrID,
										ProjectId:  prjID,
										Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
										CreatorId:  memID,
										Title:      "Refactor build queue router",
										Status:     guildhallv1.ThreadStatus_THREAD_STATUS_RUNNING,
										LastSeq:    5,
										CreatedAt:  baseTS,
										UpdatedAt:  baseTS + 5000,
									},
									RunningTurn: &guildhallv1.Turn{
										Id:          trnID,
										ThreadId:    thrID,
										InitiatorId: memID,
										State:       guildhallv1.TurnState_TURN_STATE_RUNNING,
										Backend:     "claude_code",
										StartedAt:   i64(baseTS + 4000),
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Member sends a STEER message; running turn enters STEERING",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   6,
							At:    baseTS + 6000,
							Type:  "message.added",
							Payload: &guildhallv1.Event_MessageAdded{
								MessageAdded: &guildhallv1.MessagePayload{
									By: memID,
									Message: &guildhallv1.Message{
										Id:          "msg_01J00000000000000000000010",
										ThreadId:    thrID,
										Seq:         6,
										SenderId:    memID,
										ClientMsgId: "cmsg_steer_1",
										Kind:        guildhallv1.MessageKind_MESSAGE_KIND_PROMPT,
										Mode:        guildhallv1.MessageMode_MESSAGE_MODE_STEER,
										State:       guildhallv1.MessageState_MESSAGE_STATE_IN_TURN,
										Text:        "Keep node_required separate from heavy_window.",
										TurnId:      trnID,
										CreatedAt:   baseTS + 6000,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent acknowledges steer with text delta; turn returns to RUNNING",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   7,
							At:    baseTS + 6500,
							Type:  "agent.text.delta",
							Payload: &guildhallv1.Event_AgentTextDelta{
								AgentTextDelta: &guildhallv1.AgentText{
									TurnId: trnID,
									ItemId: "txt_steer_1",
									Text:   "Understood — separating node_required from heavy_window.",
								},
							},
						},
					},
				},
			},
			{
				comment: "Agent asks a clarifying question; thread enters NEEDS_INPUT",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   8,
							At:    baseTS + 7000,
							Type:  "agent.question",
							Payload: &guildhallv1.Event_AgentQuestion{
								AgentQuestion: &guildhallv1.AgentQuestion{
									TurnId:   trnID,
									Question: "Should cloud runners also accept overflow standard jobs?",
									Options:  []string{"Heavy only", "Heavy and overflow"},
								},
							},
						},
					},
				},
			},
			{
				comment: "Member answers the question; NEEDS_INPUT clears back to RUNNING",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   9,
							At:    baseTS + 8000,
							Type:  "message.added",
							Payload: &guildhallv1.Event_MessageAdded{
								MessageAdded: &guildhallv1.MessagePayload{
									By: memID,
									Message: &guildhallv1.Message{
										Id:          "msg_01J00000000000000000000011",
										ThreadId:    thrID,
										Seq:         9,
										SenderId:    memID,
										ClientMsgId: "cmsg_answer_1",
										Kind:        guildhallv1.MessageKind_MESSAGE_KIND_PROMPT,
										Mode:        guildhallv1.MessageMode_MESSAGE_MODE_STEER,
										State:       guildhallv1.MessageState_MESSAGE_STATE_IN_TURN,
										Text:        "Heavy only.",
										TurnId:      trnID,
										CreatedAt:   baseTS + 8000,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Turn waits on exclusive_window with window_end_at timestamp (no hardcoded clock string)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   10,
							At:    baseTS + 9000,
							Type:  "turn.waiting",
							Payload: &guildhallv1.Event_TurnWaiting{
								TurnWaiting: &guildhallv1.TurnWaiting{
									TurnId: trnID,
									Reason: "exclusive_window",
									Detail: &guildhallv1.TurnWaitingDetail{
										WindowEndAt: i64(baseTS + 14400000),
										ActionKey:   "turn.wait.exclusiveWindow",
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Member queues a follow-up message, edits it, then withdraws it",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   11,
							At:    baseTS + 10000,
							Type:  "message.added",
							Payload: &guildhallv1.Event_MessageAdded{
								MessageAdded: &guildhallv1.MessagePayload{
									By: memID,
									Message: &guildhallv1.Message{
										Id:          "msg_01J00000000000000000000012",
										ThreadId:    thrID,
										Seq:         11,
										SenderId:    memID,
										ClientMsgId: "cmsg_q_1",
										Kind:        guildhallv1.MessageKind_MESSAGE_KIND_PROMPT,
										Mode:        guildhallv1.MessageMode_MESSAGE_MODE_QUEUE,
										State:       guildhallv1.MessageState_MESSAGE_STATE_QUEUED,
										Text:        "Also update docs",
										CreatedAt:   baseTS + 10000,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Member edits queued message before it enters a turn",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   12,
							At:    baseTS + 11000,
							Type:  "message.edited",
							Payload: &guildhallv1.Event_MessageEdited{
								MessageEdited: &guildhallv1.MessagePayload{
									By: memID,
									Message: &guildhallv1.Message{
										Id:          "msg_01J00000000000000000000012",
										ThreadId:    thrID,
										Seq:         11,
										SenderId:    memID,
										ClientMsgId: "cmsg_q_1",
										Kind:        guildhallv1.MessageKind_MESSAGE_KIND_PROMPT,
										Mode:        guildhallv1.MessageMode_MESSAGE_MODE_QUEUE,
										State:       guildhallv1.MessageState_MESSAGE_STATE_QUEUED,
										Text:        "Also update buildq README and tests",
										CreatedAt:   baseTS + 10000,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Member withdraws queued message and queue.changed confirms empty queue",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   13,
									At:    baseTS + 12000,
									Type:  "message.withdrawn",
									Payload: &guildhallv1.Event_MessageWithdrawn{
										MessageWithdrawn: &guildhallv1.MessagePayload{
											By: memID,
											Message: &guildhallv1.Message{
												Id:          "msg_01J00000000000000000000012",
												ThreadId:    thrID,
												Seq:         11,
												SenderId:    memID,
												ClientMsgId: "cmsg_q_1",
												Kind:        guildhallv1.MessageKind_MESSAGE_KIND_PROMPT,
												Mode:        guildhallv1.MessageMode_MESSAGE_MODE_QUEUE,
												State:       guildhallv1.MessageState_MESSAGE_STATE_WITHDRAWN,
												Text:        "Also update buildq README and tests",
												CreatedAt:   baseTS + 10000,
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   14,
									At:    baseTS + 12050,
									Type:  "queue.changed",
									Payload: &guildhallv1.Event_QueueChanged{
										QueueChanged: &guildhallv1.QueueChanged{
											ThreadId:   thrID,
											MessageIds: []string{},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func scenarioThreadStop() scenarioSpec {
	const (
		thrID = "thr_01J00000000000000000000003"
		topic = "thread:" + thrID
		prjID = "prj_01J00000000000000000000002"
		memID = "mem_01J00000000000000000000001"
		trnID = "trn_01J00000000000000000000003"
	)
	return scenarioSpec{
		name:        "03_thread_stop",
		description: "Turn acquires branch lock, requests Feishu approval and release sign-off, is stopped by a person (TURN_STATE_STOPPED -> THREAD_STATUS_STOPPED -> IDLE), releases lock, and private thread moves to project.",
		topic:       topic,
		topicKind:   reducers.TopicThread,
		steps: []stepSpec{
			{
				comment: "Snapshot of a private scratch thread",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: topic,
							Seq:   1,
							State: &guildhallv1.Snapshot_Thread{
								Thread: &guildhallv1.ThreadSnapshot{
									Thread: &guildhallv1.Thread{
										Id:         thrID,
										ProjectId:  "",
										Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
										CreatorId:  memID,
										Title:      "Prepare release 1.2.0",
										Status:     guildhallv1.ThreadStatus_THREAD_STATUS_IDLE,
										LastSeq:    1,
										CreatedAt:  baseTS,
										UpdatedAt:  baseTS,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Turn starts and waits on then acquires branch lock with fencing token",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   2,
									At:    baseTS + 1000,
									Type:  "turn.started",
									Payload: &guildhallv1.Event_TurnStarted{
										TurnStarted: &guildhallv1.TurnPayload{
											Turn: &guildhallv1.Turn{
												Id:          trnID,
												ThreadId:    thrID,
												InitiatorId: memID,
												State:       guildhallv1.TurnState_TURN_STATE_RUNNING,
												Backend:     "codex",
												StartedAt:   i64(baseTS + 1000),
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   3,
									At:    baseTS + 1200,
									Type:  "lock.waiting",
									Payload: &guildhallv1.Event_LockWaiting{
										LockWaiting: &guildhallv1.LockPayload{
											Resource:      "repo:app-ios:branch:release/1.2",
											HolderTurnId:  "trn_01J00000000000000000000000",
											FencingToken:  41,
											WaitingTurnId: trnID,
										},
									},
								},
								{
									Topic: topic,
									Seq:   4,
									At:    baseTS + 1500,
									Type:  "lock.acquired",
									Payload: &guildhallv1.Event_LockAcquired{
										LockAcquired: &guildhallv1.LockPayload{
											Resource:     "repo:app-ios:branch:release/1.2",
											HolderTurnId: trnID,
											FencingToken: 42,
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Feishu approval and release sign-off requested then updated",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   5,
									At:    baseTS + 2000,
									Type:  "approval.requested",
									Payload: &guildhallv1.Event_ApprovalRequested{
										ApprovalRequested: &guildhallv1.ApprovalPayload{
											ApprovalId:     "apr_01",
											Category:       "store_publish",
											State:          "pending",
											FeishuInstance: "feishu_inst_99",
											Deadline:       i64(baseTS + 86400000),
											Summary:        "Publish iOS 1.2.0 to App Store",
										},
									},
								},
								{
									Topic: topic,
									Seq:   6,
									At:    baseTS + 2500,
									Type:  "approval.updated",
									Payload: &guildhallv1.Event_ApprovalUpdated{
										ApprovalUpdated: &guildhallv1.ApprovalPayload{
											ApprovalId:     "apr_01",
											Category:       "store_publish",
											State:          "approved",
											FeishuInstance: "feishu_inst_99",
											Deadline:       i64(baseTS + 86400000),
											Summary:        "Publish iOS 1.2.0 to App Store",
										},
									},
								},
								{
									Topic: topic,
									Seq:   7,
									At:    baseTS + 2600,
									Type:  "release.signoff.requested",
									Payload: &guildhallv1.Event_ReleaseSignoffRequested{
										ReleaseSignoffRequested: &guildhallv1.SignOffPayload{
											Request: &guildhallv1.SignOffRequest{
												RequestId:       "so_01",
												JobId:           "job_01J00000000000000000000010",
												ThreadId:        thrID,
												AppKey:          "ios-main",
												Version:         "1.2.0",
												BuildNumber:     120,
												Kind:            "release",
												RequiredSigners: 1,
												State:           guildhallv1.SignOffState_SIGN_OFF_STATE_PENDING,
												ExpiresAt:       baseTS + 86400000,
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   8,
									At:    baseTS + 2700,
									Type:  "release.signoff.updated",
									Payload: &guildhallv1.Event_ReleaseSignoffUpdated{
										ReleaseSignoffUpdated: &guildhallv1.SignOffPayload{
											Request: &guildhallv1.SignOffRequest{
												RequestId:       "so_01",
												JobId:           "job_01J00000000000000000000010",
												ThreadId:        thrID,
												AppKey:          "ios-main",
												Version:         "1.2.0",
												BuildNumber:     120,
												Kind:            "release",
												RequiredSigners: 1,
												Signers: []*guildhallv1.MemberRef{
													{MemberId: "mem_01J00000000000000000000003", Name: "Lin"},
												},
												State:     guildhallv1.SignOffState_SIGN_OFF_STATE_SIGNED_OFF,
												ExpiresAt: baseTS + 86400000,
											},
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Member stops the running turn",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   9,
							At:    baseTS + 3000,
							Type:  "turn.ended",
							Payload: &guildhallv1.Event_TurnEnded{
								TurnEnded: &guildhallv1.TurnPayload{
									Turn: &guildhallv1.Turn{
										Id:          trnID,
										ThreadId:    thrID,
										InitiatorId: memID,
										State:       guildhallv1.TurnState_TURN_STATE_STOPPED,
										Backend:     "codex",
										StartedAt:   i64(baseTS + 1000),
										EndedAt:     i64(baseTS + 3000),
										EndReason:   "stopped_by_user",
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Branch lock released and thread returns from STOPPED to IDLE",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   10,
									At:    baseTS + 3100,
									Type:  "lock.released",
									Payload: &guildhallv1.Event_LockReleased{
										LockReleased: &guildhallv1.LockPayload{
											Resource:     "repo:app-ios:branch:release/1.2",
											HolderTurnId: trnID,
											FencingToken: 42,
										},
									},
								},
								{
									Topic: topic,
									Seq:   11,
									At:    baseTS + 3200,
									Type:  "thread.status",
									Payload: &guildhallv1.Event_ThreadStatus{
										ThreadStatus: &guildhallv1.ThreadPayload{
											Thread: &guildhallv1.Thread{
												Id:     thrID,
												Status: guildhallv1.ThreadStatus_THREAD_STATUS_IDLE,
											},
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Private thread moved into shared project",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   12,
							At:    baseTS + 4000,
							Type:  "thread.moved_to_project",
							Payload: &guildhallv1.Event_ThreadMovedToProject{
								ThreadMovedToProject: &guildhallv1.ThreadPayload{
									Thread: &guildhallv1.Thread{
										Id:         thrID,
										ProjectId:  prjID,
										Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
										Title:      "Prepare release 1.2.0",
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func scenarioThreadInterrupted() scenarioSpec {
	const (
		thrID = "thr_01J00000000000000000000004"
		topic = "thread:" + thrID
		prjID = "prj_01J00000000000000000000001"
		memID = "mem_01J00000000000000000000001"
		trn1  = "trn_01J00000000000000000000004"
		trn2  = "trn_01J00000000000000000000005"
	)
	return scenarioSpec{
		name:        "04_thread_interrupted",
		description: "Crash recovery: confirmed and uncertain side effects, thread.interrupted halting turn without auto-replay (Dev Plan §0.2 item 10), and manual Continue starting a new turn.",
		topic:       topic,
		topicKind:   reducers.TopicThread,
		steps: []stepSpec{
			{
				comment: "Snapshot with running turn before crash",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: topic,
							Seq:   10,
							State: &guildhallv1.Snapshot_Thread{
								Thread: &guildhallv1.ThreadSnapshot{
									Thread: &guildhallv1.Thread{
										Id:         thrID,
										ProjectId:  prjID,
										Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
										CreatorId:  memID,
										Title:      "Push release tag and open PR",
										Status:     guildhallv1.ThreadStatus_THREAD_STATUS_RUNNING,
										LastSeq:    10,
										CreatedAt:  baseTS,
										UpdatedAt:  baseTS + 1000,
									},
									RunningTurn: &guildhallv1.Turn{
										Id:          trn1,
										ThreadId:    thrID,
										InitiatorId: memID,
										State:       guildhallv1.TurnState_TURN_STATE_RUNNING,
										Backend:     "hermes",
										StartedAt:   i64(baseTS + 1000),
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "First side effect (git.push) planned then confirmed",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   11,
									At:    baseTS + 2000,
									Type:  "side_effect.planned",
									Payload: &guildhallv1.Event_SideEffectPlanned{
										SideEffectPlanned: &guildhallv1.SideEffectPayload{
											SideEffect: &guildhallv1.SideEffect{
												Id:          "se_01",
												OriginKind:  "turn",
												OriginId:    trn1,
												ThreadId:    thrID,
												InitiatorId: memID,
												Kind:        "git.push",
												Target:      "origin/feat/tag",
												State:       guildhallv1.SideEffectState_SIDE_EFFECT_STATE_PLANNED,
												Attempts:    0,
												CreatedAt:   baseTS + 2000,
												UpdatedAt:   baseTS + 2000,
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   12,
									At:    baseTS + 2500,
									Type:  "side_effect.confirmed",
									Payload: &guildhallv1.Event_SideEffectConfirmed{
										SideEffectConfirmed: &guildhallv1.SideEffectPayload{
											SideEffect: &guildhallv1.SideEffect{
												Id:          "se_01",
												OriginKind:  "turn",
												OriginId:    trn1,
												ThreadId:    thrID,
												InitiatorId: memID,
												Kind:        "git.push",
												Target:      "origin/feat/tag",
												State:       guildhallv1.SideEffectState_SIDE_EFFECT_STATE_CONFIRMED,
												Attempts:    1,
												Result:      "pushed sha 9f3c1a2",
												CreatedAt:   baseTS + 2000,
												UpdatedAt:   baseTS + 2500,
											},
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Second side effect (github.pr) becomes UNCERTAIN after crash",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   13,
									At:    baseTS + 3000,
									Type:  "side_effect.planned",
									Payload: &guildhallv1.Event_SideEffectPlanned{
										SideEffectPlanned: &guildhallv1.SideEffectPayload{
											SideEffect: &guildhallv1.SideEffect{
												Id:          "se_02",
												OriginKind:  "turn",
												OriginId:    trn1,
												ThreadId:    thrID,
												InitiatorId: memID,
												Kind:        "github.pr",
												Target:      "CodeByVoid/app#new",
												State:       guildhallv1.SideEffectState_SIDE_EFFECT_STATE_PLANNED,
												Attempts:    1,
												CreatedAt:   baseTS + 3000,
												UpdatedAt:   baseTS + 3000,
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   14,
									At:    baseTS + 9000,
									Type:  "side_effect.uncertain",
									Payload: &guildhallv1.Event_SideEffectUncertain{
										SideEffectUncertain: &guildhallv1.SideEffectPayload{
											SideEffect: &guildhallv1.SideEffect{
												Id:          "se_02",
												OriginKind:  "turn",
												OriginId:    trn1,
												ThreadId:    thrID,
												InitiatorId: memID,
												Kind:        "github.pr",
												Target:      "CodeByVoid/app#new",
												State:       guildhallv1.SideEffectState_SIDE_EFFECT_STATE_UNCERTAIN,
												Attempts:    1,
												CreatedAt:   baseTS + 3000,
												UpdatedAt:   baseTS + 9000,
											},
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Hub recovery emits thread.interrupted; running turn becomes INTERRUPTED and waits for a person",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   15,
							At:    baseTS + 9100,
							Type:  "thread.interrupted",
							Payload: &guildhallv1.Event_ThreadInterrupted{
								ThreadInterrupted: &guildhallv1.ThreadInterrupted{
									ThreadId:  thrID,
									Confirmed: []string{"se_01"},
									Uncertain: []string{"se_02"},
								},
							},
						},
					},
				},
			},
			{
				comment: "Person resolves uncertain side effect as failed (discard/retry) and clicks Continue",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   16,
							At:    baseTS + 15000,
							Type:  "side_effect.failed",
							Payload: &guildhallv1.Event_SideEffectFailed{
								SideEffectFailed: &guildhallv1.SideEffectPayload{
									SideEffect: &guildhallv1.SideEffect{
										Id:          "se_02",
										OriginKind:  "turn",
										OriginId:    trn1,
										ThreadId:    thrID,
										InitiatorId: memID,
										Kind:        "github.pr",
										Target:      "CodeByVoid/app#new",
										State:       guildhallv1.SideEffectState_SIDE_EFFECT_STATE_FAILED,
										Attempts:    1,
										ResolvedBy:  memID,
										Resolution:  "discard",
										CreatedAt:   baseTS + 3000,
										UpdatedAt:   baseTS + 15000,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "New turn starts after Continue; interrupted state clears",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   17,
							At:    baseTS + 16000,
							Type:  "turn.started",
							Payload: &guildhallv1.Event_TurnStarted{
								TurnStarted: &guildhallv1.TurnPayload{
									Turn: &guildhallv1.Turn{
										Id:          trn2,
										ThreadId:    thrID,
										InitiatorId: memID,
										State:       guildhallv1.TurnState_TURN_STATE_RUNNING,
										Backend:     "hermes",
										StartedAt:   i64(baseTS + 16000),
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func scenarioThreadGapAndResync() scenarioSpec {
	const (
		thrID = "thr_01J00000000000000000000005"
		topic = "thread:" + thrID
		prjID = "prj_01J00000000000000000000001"
		memID = "mem_01J00000000000000000000001"
	)
	return scenarioSpec{
		name:        "05_thread_gap_and_resync",
		description: "Protocol resilience: duplicate event ignored, sequence gap triggers resync from last good seq, replay recovers gapless seq, unknown future event advances seq cleanly (§2.5), server Resync drops events until fresh Snapshot.",
		topic:       topic,
		topicKind:   reducers.TopicThread,
		steps: []stepSpec{
			{
				comment: "Initial snapshot at seq 10",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: topic,
							Seq:   10,
							State: &guildhallv1.Snapshot_Thread{
								Thread: &guildhallv1.ThreadSnapshot{
									Thread: &guildhallv1.Thread{
										Id:         thrID,
										ProjectId:  prjID,
										Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
										CreatorId:  memID,
										Title:      "Gap and resync test",
										Status:     guildhallv1.ThreadStatus_THREAD_STATUS_IDLE,
										LastSeq:    10,
										CreatedAt:  baseTS,
										UpdatedAt:  baseTS,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "In-order event seq 11 applies cleanly",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   11,
							At:    baseTS + 1000,
							Type:  "thread.renamed",
							Payload: &guildhallv1.Event_ThreadRenamed{
								ThreadRenamed: &guildhallv1.ThreadPayload{
									Thread: &guildhallv1.Thread{Id: thrID, Title: "Renamed at seq 11"},
								},
							},
						},
					},
				},
			},
			{
				comment: "Duplicate event seq 11 is ignored without mutating state",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   11,
							At:    baseTS + 1000,
							Type:  "thread.renamed",
							Payload: &guildhallv1.Event_ThreadRenamed{
								ThreadRenamed: &guildhallv1.ThreadPayload{
									Thread: &guildhallv1.Thread{Id: thrID, Title: "SHOULD NOT APPLY"},
								},
							},
						},
					},
				},
			},
			{
				comment: "Gap: seq 13 arrives while last_seq is 11 -> discarded, needs_resync from seq 11",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   13,
							At:    baseTS + 3000,
							Type:  "thread.renamed",
							Payload: &guildhallv1.Event_ThreadRenamed{
								ThreadRenamed: &guildhallv1.ThreadPayload{
									Thread: &guildhallv1.Thread{Id: thrID, Title: "Renamed at seq 13"},
								},
							},
						},
					},
				},
			},
			{
				comment: "Replay delivers missing seq 12 -> clears gap and applies",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   12,
							At:    baseTS + 2000,
							Type:  "thread.renamed",
							Payload: &guildhallv1.Event_ThreadRenamed{
								ThreadRenamed: &guildhallv1.ThreadPayload{
									Thread: &guildhallv1.Thread{Id: thrID, Title: "Renamed at seq 12"},
								},
							},
						},
					},
				},
			},
			{
				comment: "Seq 13 arrives in order now and applies",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   13,
							At:    baseTS + 3000,
							Type:  "thread.renamed",
							Payload: &guildhallv1.Event_ThreadRenamed{
								ThreadRenamed: &guildhallv1.ThreadPayload{
									Thread: &guildhallv1.Thread{Id: thrID, Title: "Renamed at seq 13"},
								},
							},
						},
					},
				},
			},
			{
				comment: "Unknown future event type at seq 14 (Dev Plan §2.5): advances last_seq to 14, leaves domain state unchanged",
				rawFrame: json.RawMessage(`{
					"event": {
						"topic": "` + topic + `",
						"seq": "14",
						"at": "1797120004000",
						"type": "future.experiment.flagged",
						"futureExperimentFlagged": {
							"experimentId": "exp_99",
							"enabled": true
						}
					}
				}`),
			},
			{
				comment: "Server sends Resync (slow_consumer): client must re-subscribe from seq 0",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Resync{
						Resync: &guildhallv1.Resync{
							Topic:  topic,
							Reason: "slow_consumer",
						},
					},
				},
			},
			{
				comment: "Event seq 15 arriving while awaiting full resync is dropped (awaiting_resync)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   15,
							At:    baseTS + 5000,
							Type:  "thread.renamed",
							Payload: &guildhallv1.Event_ThreadRenamed{
								ThreadRenamed: &guildhallv1.ThreadPayload{
									Thread: &guildhallv1.Thread{Id: thrID, Title: "Dropped while awaiting resync"},
								},
							},
						},
					},
				},
			},
			{
				comment: "Fresh snapshot at seq 20 replaces state and clears needs_resync",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic:  topic,
							Seq:    20,
							Reason: "compacted",
							State: &guildhallv1.Snapshot_Thread{
								Thread: &guildhallv1.ThreadSnapshot{
									Thread: &guildhallv1.Thread{
										Id:         thrID,
										ProjectId:  prjID,
										Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
										CreatorId:  memID,
										Title:      "Recovered at seq 20",
										Status:     guildhallv1.ThreadStatus_THREAD_STATUS_IDLE,
										LastSeq:    20,
										CreatedAt:  baseTS,
										UpdatedAt:  baseTS + 20000,
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func scenarioThreadBatchCoalescing() scenarioSpec {
	const (
		thrID = "thr_01J00000000000000000000006"
		topic = "thread:" + thrID
		prjID = "prj_01J00000000000000000000001"
		mem1  = "mem_01J00000000000000000000001"
		mem2  = "mem_01J00000000000000000000002"
		trnID = "trn_01J00000000000000000000006"
	)
	return scenarioSpec{
		name:        "06_thread_batch_coalescing",
		description: "Coalesced 50 ms Batch frames with ordered inner seqs (text deltas and terminal output chunks), plus ephemeral PresenceUpdate and TypingUpdate that never alter last_seq.",
		topic:       topic,
		topicKind:   reducers.TopicThread,
		steps: []stepSpec{
			{
				comment: "Snapshot at seq 1",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: topic,
							Seq:   1,
							State: &guildhallv1.Snapshot_Thread{
								Thread: &guildhallv1.ThreadSnapshot{
									Thread: &guildhallv1.Thread{
										Id:         thrID,
										ProjectId:  prjID,
										Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
										CreatorId:  mem1,
										Title:      "Batch delta streaming",
										Status:     guildhallv1.ThreadStatus_THREAD_STATUS_IDLE,
										LastSeq:    1,
										CreatedAt:  baseTS,
										UpdatedAt:  baseTS,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Ephemeral PresenceUpdate (unsorted input -> canonical sorted member_id, last_seq unchanged)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_PresenceUpdate{
						PresenceUpdate: &guildhallv1.PresenceUpdate{
							ThreadId: thrID,
							Members: []*guildhallv1.MemberPresence{
								{MemberId: mem2, State: guildhallv1.PresenceState_PRESENCE_STATE_OPEN},
								{MemberId: mem1, State: guildhallv1.PresenceState_PRESENCE_STATE_FOCUSED},
							},
						},
					},
				},
			},
			{
				comment: "Ephemeral TypingUpdate records typing member without changing last_seq",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_TypingUpdate{
						TypingUpdate: &guildhallv1.TypingUpdate{
							ThreadId: thrID,
							MemberId: mem1,
						},
					},
				},
			},
			{
				comment: "Turn starts at seq 2",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   2,
							At:    baseTS + 1000,
							Type:  "turn.started",
							Payload: &guildhallv1.Event_TurnStarted{
								TurnStarted: &guildhallv1.TurnPayload{
									Turn: &guildhallv1.Turn{
										Id:          trnID,
										ThreadId:    thrID,
										InitiatorId: mem1,
										State:       guildhallv1.TurnState_TURN_STATE_RUNNING,
										Backend:     "hermes",
										StartedAt:   i64(baseTS + 1000),
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Coalesced Batch of 4 text deltas (seqs 3..6)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   3,
									At:    baseTS + 1010,
									Type:  "agent.text.delta",
									Payload: &guildhallv1.Event_AgentTextDelta{
										AgentTextDelta: &guildhallv1.AgentText{TurnId: trnID, ItemId: "it_1", Text: "Running "},
									},
								},
								{
									Topic: topic,
									Seq:   4,
									At:    baseTS + 1020,
									Type:  "agent.text.delta",
									Payload: &guildhallv1.Event_AgentTextDelta{
										AgentTextDelta: &guildhallv1.AgentText{TurnId: trnID, ItemId: "it_1", Text: "the "},
									},
								},
								{
									Topic: topic,
									Seq:   5,
									At:    baseTS + 1030,
									Type:  "agent.text.delta",
									Payload: &guildhallv1.Event_AgentTextDelta{
										AgentTextDelta: &guildhallv1.AgentText{TurnId: trnID, ItemId: "it_1", Text: "conformance "},
									},
								},
								{
									Topic: topic,
									Seq:   6,
									At:    baseTS + 1040,
									Type:  "agent.text.delta",
									Payload: &guildhallv1.Event_AgentTextDelta{
										AgentTextDelta: &guildhallv1.AgentText{TurnId: trnID, ItemId: "it_1", Text: "suite."},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Coalesced Batch of tool start, 2 terminal chunks, tool update, and tool end (seqs 7..11)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   7,
									At:    baseTS + 1100,
									Type:  "agent.tool.started",
									Payload: &guildhallv1.Event_AgentToolStarted{
										AgentToolStarted: &guildhallv1.AgentTool{
											TurnId: trnID, CallId: "c_batch", Tool: "shell", Title: "make conformance", State: "running",
										},
									},
								},
								{
									Topic: topic,
									Seq:   8,
									At:    baseTS + 1110,
									Type:  "agent.terminal.output",
									Payload: &guildhallv1.Event_AgentTerminalOutput{
										AgentTerminalOutput: &guildhallv1.AgentTerminalOutput{
											TurnId: trnID, CallId: "c_batch", Data: []byte("PASS "),
										},
									},
								},
								{
									Topic: topic,
									Seq:   9,
									At:    baseTS + 1120,
									Type:  "agent.terminal.output",
									Payload: &guildhallv1.Event_AgentTerminalOutput{
										AgentTerminalOutput: &guildhallv1.AgentTerminalOutput{
											TurnId: trnID, CallId: "c_batch", Data: []byte("14/14\n"),
										},
									},
								},
								{
									Topic: topic,
									Seq:   10,
									At:    baseTS + 1130,
									Type:  "agent.tool.updated",
									Payload: &guildhallv1.Event_AgentToolUpdated{
										AgentToolUpdated: &guildhallv1.AgentTool{
											TurnId: trnID, CallId: "c_batch", OutputSummary: "14/14 fixtures checked", State: "running",
										},
									},
								},
								{
									Topic: topic,
									Seq:   11,
									At:    baseTS + 1140,
									Type:  "agent.tool.ended",
									Payload: &guildhallv1.Event_AgentToolEnded{
										AgentToolEnded: &guildhallv1.AgentTool{
											TurnId: trnID, CallId: "c_batch", OutputSummary: "14/14 fixtures passed", State: "succeeded", ExitCode: i32(0),
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Final text and turn completion",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   12,
									At:    baseTS + 1200,
									Type:  "agent.text.final",
									Payload: &guildhallv1.Event_AgentTextFinal{
										AgentTextFinal: &guildhallv1.AgentText{
											TurnId:    trnID,
											ItemId:    "it_1",
											Text:      "Running the conformance suite. All 14 fixtures passed.",
											MessageId: "msg_01J00000000000000000000020",
										},
									},
								},
								{
									Topic: topic,
									Seq:   13,
									At:    baseTS + 1300,
									Type:  "turn.ended",
									Payload: &guildhallv1.Event_TurnEnded{
										TurnEnded: &guildhallv1.TurnPayload{
											Turn: &guildhallv1.Turn{
												Id:          trnID,
												ThreadId:    thrID,
												InitiatorId: mem1,
												State:       guildhallv1.TurnState_TURN_STATE_COMPLETED,
												Backend:     "hermes",
												StartedAt:   i64(baseTS + 1000),
												EndedAt:     i64(baseTS + 1300),
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}
