package main

import (
	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func scenarioBuildqRoutingAndWindow() scenarioSpec {
	const (
		job1 = "job_01J00000000000000000000001"
		job2 = "job_01J00000000000000000000002"
	)
	return scenarioSpec{
		name:        "07_buildq_routing_and_window",
		description: "Build queue on 8 GB baseline: heavy job queued with null eta_at (< 3 samples) waiting for window, routed to node and cloud runner (node_required), eta_at populated then cleared, manual Run heavy jobs now window attribution, progress, completion, and queue pause.",
		topic:       "buildq",
		topicKind:   reducers.TopicBuildq,
		steps: []stepSpec{
			{
				comment: "Initial empty build queue snapshot",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "buildq",
							Seq:   1,
							State: &guildhallv1.Snapshot_Buildq{
								Buildq: &guildhallv1.BuildqSnapshot{
									Status: &guildhallv1.QueueStatus{
										Paused: false,
										Length: 0,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Heavy iOS build queued with null eta_at (< 3 samples, R48) routed to exclusive window",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "buildq",
							Seq:   2,
							At:    baseTS + 1000,
							Type:  "build.job.queued",
							Payload: &guildhallv1.Event_BuildJobQueued{
								BuildJobQueued: &guildhallv1.BuildJobPayload{
									Position: 1,
									EtaAt:    nil, // < 3 samples
									Route: &guildhallv1.Route{
										Kind:      guildhallv1.RouteKind_ROUTE_KIND_WINDOW,
										Label:     "window",
										ReasonKey: "job.wait.heavyWindow",
									},
									Job: &guildhallv1.BuildJob{
										Id:            job1,
										Kind:          guildhallv1.JobKind_JOB_KIND_PACKAGE,
										ProjectId:     "prj_01J00000000000000000000001",
										ThreadId:      "thr_01J00000000000000000000001",
										InitiatorId:   "mem_01J00000000000000000000001",
										Priority:      guildhallv1.JobPriority_JOB_PRIORITY_NORMAL,
										State:         guildhallv1.JobState_JOB_STATE_QUEUED,
										EnqueuedAt:    baseTS + 1000,
										ResourceClass: guildhallv1.ResourceClass_RESOURCE_CLASS_HEAVY,
										WaitingReason: "heavy_window",
										Title:         "Archive iOS app",
										HeavyType:     "xcode_archive",
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Second heavy job (node_required Android emulator) queued then routed to cloud runner",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: "buildq",
									Seq:   3,
									At:    baseTS + 2000,
									Type:  "build.job.queued",
									Payload: &guildhallv1.Event_BuildJobQueued{
										BuildJobQueued: &guildhallv1.BuildJobPayload{
											Position: 2,
											EtaAt:    i64(baseTS + 300000),
											Job: &guildhallv1.BuildJob{
												Id:            job2,
												Kind:          guildhallv1.JobKind_JOB_KIND_UI_TEST,
												ProjectId:     "prj_01J00000000000000000000001",
												ThreadId:      "thr_01J00000000000000000000002",
												InitiatorId:   "mem_01J00000000000000000000002",
												Priority:      guildhallv1.JobPriority_JOB_PRIORITY_NORMAL,
												State:         guildhallv1.JobState_JOB_STATE_QUEUED,
												EnqueuedAt:    baseTS + 2000,
												ResourceClass: guildhallv1.ResourceClass_RESOURCE_CLASS_HEAVY,
												NodeRequired:  true,
												Title:         "Android instrumented tests",
												HeavyType:     "android_emulator",
											},
										},
									},
								},
								{
									Topic: "buildq",
									Seq:   4,
									At:    baseTS + 2500,
									Type:  "build.job.routed",
									Payload: &guildhallv1.Event_BuildJobRouted{
										BuildJobRouted: &guildhallv1.BuildJobRouted{
											JobId: job2,
											Route: &guildhallv1.Route{
												Kind:            guildhallv1.RouteKind_ROUTE_KIND_CLOUD,
												CloudRunnerId:   "cr_01",
												CloudRunnerName: "gha-android-arm64",
												Label:           "cloud: gha-android-arm64",
												ReasonKey:       "job.route.cloud",
											},
											NodeRequired: true,
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Position update supplies eta_at for job 1 once samples exist, then routes job 1 to build node",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: "buildq",
									Seq:   5,
									At:    baseTS + 3000,
									Type:  "build.job.position",
									Payload: &guildhallv1.Event_BuildJobPosition{
										BuildJobPosition: &guildhallv1.BuildJobPayload{
											Job:      &guildhallv1.BuildJob{Id: job1, Kind: guildhallv1.JobKind_JOB_KIND_PACKAGE, State: guildhallv1.JobState_JOB_STATE_QUEUED, ResourceClass: guildhallv1.ResourceClass_RESOURCE_CLASS_HEAVY, EnqueuedAt: baseTS + 1000, Title: "Archive iOS app"},
											Position: 1,
											EtaAt:    i64(baseTS + 120000),
										},
									},
								},
								{
									Topic: "buildq",
									Seq:   6,
									At:    baseTS + 3500,
									Type:  "build.job.routed",
									Payload: &guildhallv1.Event_BuildJobRouted{
										BuildJobRouted: &guildhallv1.BuildJobRouted{
											JobId: job1,
											Node:  "Lin's Mac Studio",
											Route: &guildhallv1.Route{
												Kind:      guildhallv1.RouteKind_ROUTE_KIND_NODE,
												NodeId:    "nod_01",
												NodeName:  "Lin's Mac Studio",
												Label:     "node: Lin's Mac Studio",
												ReasonKey: "job.route.node",
											},
											NodeRequired: false,
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Admin triggers Run heavy jobs now manual window (R14, R48 attribution)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "buildq",
							Seq:   7,
							At:    baseTS + 4000,
							Type:  "build.job.manual_window",
							Payload: &guildhallv1.Event_BuildJobManualWindow{
								BuildJobManualWindow: &guildhallv1.ManualWindowPayload{
									ManualWindow: &guildhallv1.ManualWindow{
										By:     "mem_01J00000000000000000000003",
										ByName: "Lin",
										At:     baseTS + 4000,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Job 1 starts, reports progress, and succeeds",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: "buildq",
									Seq:   8,
									At:    baseTS + 5000,
									Type:  "build.job.started",
									Payload: &guildhallv1.Event_BuildJobStarted{
										BuildJobStarted: &guildhallv1.BuildJobPayload{
											Job: &guildhallv1.BuildJob{
												Id:            job1,
												Kind:          guildhallv1.JobKind_JOB_KIND_PACKAGE,
												State:         guildhallv1.JobState_JOB_STATE_RUNNING,
												EnqueuedAt:    baseTS + 1000,
												StartedAt:     i64(baseTS + 5000),
												ResourceClass: guildhallv1.ResourceClass_RESOURCE_CLASS_HEAVY,
												RanOn:         "node: Lin's Mac Studio",
												Title:         "Archive iOS app",
											},
										},
									},
								},
								{
									Topic: "buildq",
									Seq:   9,
									At:    baseTS + 25000,
									Type:  "build.job.progress",
									Payload: &guildhallv1.Event_BuildJobProgress{
										BuildJobProgress: &guildhallv1.BuildJobPayload{
											Job:     &guildhallv1.BuildJob{Id: job1, Kind: guildhallv1.JobKind_JOB_KIND_PACKAGE, State: guildhallv1.JobState_JOB_STATE_RUNNING, EnqueuedAt: baseTS + 1000, StartedAt: i64(baseTS + 5000), Title: "Archive iOS app"},
											Percent: i32(60),
											Label:   "Compiling Swift targets",
										},
									},
								},
								{
									Topic: "buildq",
									Seq:   10,
									At:    baseTS + 60000,
									Type:  "build.job.ended",
									Payload: &guildhallv1.Event_BuildJobEnded{
										BuildJobEnded: &guildhallv1.BuildJobPayload{
											Job: &guildhallv1.BuildJob{
												Id:         job1,
												Kind:       guildhallv1.JobKind_JOB_KIND_PACKAGE,
												State:      guildhallv1.JobState_JOB_STATE_SUCCEEDED,
												EnqueuedAt: baseTS + 1000,
												StartedAt:  i64(baseTS + 5000),
												EndedAt:    i64(baseTS + 60000),
												ExitCode:   i32(0),
												RanOn:      "node: Lin's Mac Studio",
												Title:      "Archive iOS app",
											},
											Summary: "IPA archived in 55 s",
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "buildq.changed updates queue paused state and remaining queued jobs",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "buildq",
							Seq:   11,
							At:    baseTS + 70000,
							Type:  "buildq.changed",
							Payload: &guildhallv1.Event_BuildqChanged{
								BuildqChanged: &guildhallv1.BuildqChanged{
									Jobs: []*guildhallv1.BuildJob{
										{
											Id:            job2,
											Kind:          guildhallv1.JobKind_JOB_KIND_UI_TEST,
											State:         guildhallv1.JobState_JOB_STATE_QUEUED,
											Position:      1,
											EtaAt:         nil,
											NodeRequired:  true,
											ResourceClass: guildhallv1.ResourceClass_RESOURCE_CLASS_HEAVY,
											Title:         "Android instrumented tests",
										},
									},
									Status: &guildhallv1.QueueStatus{
										Paused:   true,
										PausedBy: "mem_01J00000000000000000000003",
										PausedAt: i64(baseTS + 70000),
										Length:   1,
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

func scenarioJobLogAndLifecycle() scenarioSpec {
	const (
		jobID = "job_01J00000000000000000000042"
		topic = "job:" + jobID
	)
	return scenarioSpec{
		name:        "08_job_log_and_lifecycle",
		description: "Single build job topic: initial JobSnapshot with tail bytes, contiguous job.log append, overlapping reconnect log chunk deduplication, progress update, and unsigned Windows MSIX artifact completion (R45).",
		topic:       topic,
		topicKind:   reducers.TopicJob,
		steps: []stepSpec{
			{
				comment: "Initial job snapshot with 16 bytes of log tail starting at offset 0",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: topic,
							Seq:   1,
							State: &guildhallv1.Snapshot_Job{
								Job: &guildhallv1.JobSnapshot{
									Job: &guildhallv1.BuildJob{
										Id:            jobID,
										Kind:          guildhallv1.JobKind_JOB_KIND_WINDOWS,
										ProjectId:     "prj_01J00000000000000000000001",
										ThreadId:      "thr_01J00000000000000000000001",
										State:         guildhallv1.JobState_JOB_STATE_RUNNING,
										EnqueuedAt:    baseTS,
										StartedAt:     i64(baseTS + 500),
										ResourceClass: guildhallv1.ResourceClass_RESOURCE_CLASS_HEAVY,
										Title:         "Build Windows MSIX",
									},
									LogTail:   []byte("==> build start\n"),
									LogOffset: 0,
								},
							},
						},
					},
				},
			},
			{
				comment: "Contiguous job.log chunk at offset 16",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   2,
							At:    baseTS + 1000,
							Type:  "job.log",
							Payload: &guildhallv1.Event_JobLog{
								JobLog: &guildhallv1.JobLogPayload{
									JobId:  jobID,
									Offset: 16,
									Data:   []byte("dotnet build OK\n"),
								},
							},
						},
					},
				},
			},
			{
				comment: "Overlapping job.log chunk starting at offset 28 appends only new suffix bytes",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   3,
							At:    baseTS + 1500,
							Type:  "job.log",
							Payload: &guildhallv1.Event_JobLog{
								JobLog: &guildhallv1.JobLogPayload{
									JobId:  jobID,
									Offset: 28,
									Data:   []byte(" OK\npackaged MSIX\n"),
								},
							},
						},
					},
				},
			},
			{
				comment: "Job progress reaches 90%",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   4,
							At:    baseTS + 2000,
							Type:  "build.job.progress",
							Payload: &guildhallv1.Event_BuildJobProgress{
								BuildJobProgress: &guildhallv1.BuildJobPayload{
									Percent: i32(90),
									Label:   "Uploading MSIX artifact",
								},
							},
						},
					},
				},
			},
			{
				comment: "Job finishes with unsigned Windows label (R45 provider none)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   5,
							At:    baseTS + 3000,
							Type:  "build.job.ended",
							Payload: &guildhallv1.Event_BuildJobEnded{
								BuildJobEnded: &guildhallv1.BuildJobPayload{
									Job: &guildhallv1.BuildJob{
										Id:         jobID,
										Kind:       guildhallv1.JobKind_JOB_KIND_WINDOWS,
										ProjectId:  "prj_01J00000000000000000000001",
										ThreadId:   "thr_01J00000000000000000000001",
										State:      guildhallv1.JobState_JOB_STATE_SUCCEEDED,
										EnqueuedAt: baseTS,
										StartedAt:  i64(baseTS + 500),
										EndedAt:    i64(baseTS + 3000),
										ExitCode:   i32(0),
										RanOn:      "node: Win-Builder-01",
										Title:      "Build Windows MSIX",
										SignedWith: &guildhallv1.SignedWith{
											AppKey: "guildhall-win",
											Method: "none",
											Label:  "unsigned",
										},
										Artifacts: []*guildhallv1.Artifact{
											{
												Name:           "GuildHall-1.0.42.msix",
												Sha256:         "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
												SizeBytes:      24117248,
												RetentionClass: "release",
											},
										},
									},
									Summary: "MSIX built (Unsigned)",
								},
							},
						},
					},
				},
			},
		},
	}
}

func scenarioHubProfileAlertsOnDuty() scenarioSpec {
	admin1 := &guildhallv1.MemberRef{MemberId: "mem_01J00000000000000000000001", Name: "Lin"}
	admin2 := &guildhallv1.MemberRef{MemberId: "mem_01J00000000000000000000002", Name: "Chen"}
	return scenarioSpec{
		name:        "09_hub_profile_alerts_onduty",
		description: "Hub topic & HubStatus frames: 8 GB baseline profile change (restart_needed), multi-reason header indicator priority (ON_BATTERY > MEMORY_PRESSURE > WINDOW_ACTIVE), healthy reset, custom 22:00-02:00 window edit, on-duty rotation, alert raise/dedupe/ack/assign/resolve/clear, node state, two-person approval, member deactivation & handover.",
		topic:       "hub",
		topicKind:   reducers.TopicHub,
		steps: []stepSpec{
			{
				comment: "Healthy HubSnapshot on 8 GB baseline (lean)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "hub",
							Seq:   1,
							State: &guildhallv1.Snapshot_Hub{
								Hub: &guildhallv1.HubSnapshot{
									Status: &guildhallv1.HubStatus{
										SentAt: baseTS,
										Profile: &guildhallv1.HubProfile{
											Name:          guildhallv1.ProfileName_PROFILE_NAME_LEAN,
											MemoryBytes:   8589934592,
											DiskClass:     "small",
											Forced:        false,
											RestartNeeded: false,
											DisplayName:   "8 GB baseline",
											DisplayKey:    "hub.profile.chip.lean",
											Detected:      guildhallv1.ProfileName_PROFILE_NAME_LEAN,
										},
										Memory: &guildhallv1.MemoryStatus{
											Pressure:   guildhallv1.MemoryPressure_MEMORY_PRESSURE_NORMAL,
											UsedBytes:  4294967296,
											TotalBytes: 8589934592,
										},
										Disk: &guildhallv1.DiskStatus{
											UsedPercent: 48,
											Level:       0,
											FreeBytes:   256000000000,
										},
										Window: &guildhallv1.WindowStatus{
											Enabled:       true,
											Effective:     true,
											Active:        false,
											Start:         "01:00",
											End:           "05:00",
											Days:          []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
											State:         guildhallv1.WindowState_WINDOW_STATE_SCHEDULED,
											ConfigVersion: 1,
										},
										Alerts: &guildhallv1.AlertCounts{},
									},
									OnDuty: &guildhallv1.OnDutyNow{
										Primary:          &guildhallv1.OnDutyPerson{MemberId: admin1.MemberId, Name: admin1.Name, Until: baseTS + 86400000},
										Backup:           &guildhallv1.OnDutyPerson{MemberId: admin2.MemberId, Name: admin2.Name, Until: baseTS + 86400000},
										RosterConfigured: true,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "hub.profile event records profile change requiring restart",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "hub",
							Seq:   2,
							At:    baseTS + 1000,
							Type:  "hub.profile",
							Payload: &guildhallv1.Event_HubProfile{
								HubProfile: &guildhallv1.HubProfilePayload{
									Profile: &guildhallv1.HubProfile{
										Name:          guildhallv1.ProfileName_PROFILE_NAME_STANDARD,
										MemoryBytes:   17179869184,
										DiskClass:     "medium",
										Forced:        true,
										RestartNeeded: true,
										DisplayName:   "16 GB",
										DisplayKey:    "hub.profile.chip.standard",
										Detected:      guildhallv1.ProfileName_PROFILE_NAME_STANDARD,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Standalone HubStatus frame with 3 degraded reasons: ON_BATTERY outranks MEMORY_PRESSURE and WINDOW_ACTIVE (extra_count=2), last_seq unchanged",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_HubStatus{
						HubStatus: &guildhallv1.HubStatus{
							SentAt: baseTS + 2000,
							Degraded: []*guildhallv1.DegradedReason{
								{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE, Since: baseTS + 1500, ExpectedUntil: i64(baseTS + 14400000)},
								{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE, Since: baseTS + 1800, ExpectedDurationS: i64(90)},
								{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_ON_BATTERY, Since: baseTS + 1950, Params: map[string]string{"minutes": "18"}},
							},
							AffectsMe: []guildhallv1.DegradedKind{
								guildhallv1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE,
								guildhallv1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE,
							},
							Ups: &guildhallv1.UpsStatus{
								Present:     true,
								OnBattery:   true,
								Percent:     72,
								MinutesLeft: 18,
								State:       guildhallv1.UpsState_UPS_STATE_ON_BATTERY,
							},
						},
					},
				},
			},
			{
				comment: "HubStatus returns healthy -> header_indicator hidden",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_HubStatus{
						HubStatus: &guildhallv1.HubStatus{
							SentAt: baseTS + 3000,
							Ups: &guildhallv1.UpsStatus{
								Present:   true,
								OnBattery: false,
								Percent:   100,
								State:     guildhallv1.UpsState_UPS_STATE_NORMAL,
							},
						},
					},
				},
			},
			{
				comment: "Custom cross-midnight exclusive window (22:00 to 02:00) saved with derived schedules (R12, R37) and hub.window manual attribution",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: "hub",
									Seq:   3,
									At:    baseTS + 4000,
									Type:  "window.changed",
									Payload: &guildhallv1.Event_WindowChanged{
										WindowChanged: &guildhallv1.WindowChanged{
											Setting: &guildhallv1.ExclusiveWindowSetting{
												Enabled: true,
												Start:   "22:00",
												End:     "02:00",
												Days:    []string{"mon", "tue", "wed", "thu", "fri"},
												Tz:      "hub_local",
											},
											Version: 2,
											By:      admin1.MemberId,
											DerivedTimes: map[string]string{
												"cleanup_nightly": "23:30",
												"cleanup_sunday":  "00:30",
												"restore_drill":   "02:30",
											},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   4,
									At:    baseTS + 4500,
									Type:  "hub.window",
									Payload: &guildhallv1.Event_HubWindow{
										HubWindow: &guildhallv1.HubWindowPayload{
											Window: &guildhallv1.WindowStatus{
												Enabled:          true,
												Effective:        true,
												Active:           true,
												Manual:           true,
												Start:            "22:00",
												End:              "02:00",
												Days:             []string{"mon", "tue", "wed", "thu", "fri"},
												State:            guildhallv1.WindowState_WINDOW_STATE_ACTIVE,
												HeavyJobsWaiting: 2,
												ConfigVersion:    2,
											},
											ManualBy: admin1.Name,
											ManualAt: i64(baseTS + 4500),
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "Alert raised, deduplicated repeat (count=2), acked, assigned, resolved, plus alert.cleared auto-resolve and onduty.changed",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: "hub",
									Seq:   5,
									At:    baseTS + 5000,
									Type:  "alert.raised",
									Payload: &guildhallv1.Event_AlertRaised{
										AlertRaised: &guildhallv1.AlertPayload{
											Alert: &guildhallv1.Alert{
												Id:         "alt_01",
												Kind:       "node_offline",
												Severity:   guildhallv1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
												State:      guildhallv1.AlertState_ALERT_STATE_OPEN,
												Source:     "C15 nodes",
												SubjectRef: "nod_01",
												TitleKey:   "alert.node_offline.title",
												CreatedAt:  baseTS + 5000,
												LastSeenAt: baseTS + 5000,
												Count:      1,
												RoutedTo:   admin1,
												DedupeKey:  "node_offline:nod_01",
											},
											OpenCounts: &guildhallv1.AlertCounts{Open: 1, Critical: 1, Unacknowledged: 1},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   6,
									At:    baseTS + 5500,
									Type:  "alert.raised",
									Payload: &guildhallv1.Event_AlertRaised{
										AlertRaised: &guildhallv1.AlertPayload{
											Alert: &guildhallv1.Alert{
												Id:         "alt_01",
												Kind:       "node_offline",
												Severity:   guildhallv1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
												State:      guildhallv1.AlertState_ALERT_STATE_OPEN,
												Source:     "C15 nodes",
												SubjectRef: "nod_01",
												TitleKey:   "alert.node_offline.title",
												CreatedAt:  baseTS + 5000,
												LastSeenAt: baseTS + 5500,
												Count:      2,
												RoutedTo:   admin1,
												DedupeKey:  "node_offline:nod_01",
											},
											OpenCounts: &guildhallv1.AlertCounts{Open: 1, Critical: 1, Unacknowledged: 1},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   7,
									At:    baseTS + 6000,
									Type:  "alert.acked",
									Payload: &guildhallv1.Event_AlertAcked{
										AlertAcked: &guildhallv1.AlertPayload{
											By:         admin1.MemberId,
											ClientKind: guildhallv1.ClientKind_CLIENT_KIND_IOS,
											Alert: &guildhallv1.Alert{
												Id:         "alt_01",
												Kind:       "node_offline",
												Severity:   guildhallv1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
												State:      guildhallv1.AlertState_ALERT_STATE_ACKED,
												Source:     "C15 nodes",
												SubjectRef: "nod_01",
												TitleKey:   "alert.node_offline.title",
												CreatedAt:  baseTS + 5000,
												LastSeenAt: baseTS + 5500,
												Count:      2,
												RoutedTo:   admin1,
												AckedBy:    admin1,
												AckedAt:    i64(baseTS + 6000),
												DedupeKey:  "node_offline:nod_01",
											},
											OpenCounts: &guildhallv1.AlertCounts{Open: 1, Critical: 1, Unacknowledged: 0},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   8,
									At:    baseTS + 6500,
									Type:  "alert.assigned",
									Payload: &guildhallv1.Event_AlertAssigned{
										AlertAssigned: &guildhallv1.AlertPayload{
											By: admin1.MemberId,
											Alert: &guildhallv1.Alert{
												Id:         "alt_01",
												Kind:       "node_offline",
												Severity:   guildhallv1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
												State:      guildhallv1.AlertState_ALERT_STATE_ACKED,
												Source:     "C15 nodes",
												SubjectRef: "nod_01",
												TitleKey:   "alert.node_offline.title",
												CreatedAt:  baseTS + 5000,
												LastSeenAt: baseTS + 5500,
												Count:      2,
												RoutedTo:   admin1,
												AssignedTo: admin2,
												AckedBy:    admin1,
												AckedAt:    i64(baseTS + 6000),
												DedupeKey:  "node_offline:nod_01",
											},
											OpenCounts: &guildhallv1.AlertCounts{Open: 1, Critical: 1, Unacknowledged: 0},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   9,
									At:    baseTS + 7000,
									Type:  "alert.resolved",
									Payload: &guildhallv1.Event_AlertResolved{
										AlertResolved: &guildhallv1.AlertPayload{
											By: admin2.MemberId,
											Alert: &guildhallv1.Alert{
												Id:         "alt_01",
												Kind:       "node_offline",
												Severity:   guildhallv1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
												State:      guildhallv1.AlertState_ALERT_STATE_RESOLVED,
												ResolvedBy: admin2,
												ResolvedAt: i64(baseTS + 7000),
												Note:       "Node rebooted and back online",
											},
											OpenCounts: &guildhallv1.AlertCounts{},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   10,
									At:    baseTS + 7100,
									Type:  "alert.raised",
									Payload: &guildhallv1.Event_AlertRaised{
										AlertRaised: &guildhallv1.AlertPayload{
											Alert: &guildhallv1.Alert{
												Id:         "alt_02",
												Kind:       "hub_memory_pressure",
												Severity:   guildhallv1.AlertSeverity_ALERT_SEVERITY_WARNING,
												State:      guildhallv1.AlertState_ALERT_STATE_OPEN,
												Source:     "C24 alerts",
												SubjectRef: "hub",
												TitleKey:   "alert.hub_memory_pressure.title",
												CreatedAt:  baseTS + 7100,
												LastSeenAt: baseTS + 7100,
												Count:      1,
												RoutedTo:   admin1,
												DedupeKey:  "hub_memory_pressure:hub",
											},
											OpenCounts: &guildhallv1.AlertCounts{Open: 1, Warning: 1, Unacknowledged: 1},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   11,
									At:    baseTS + 7300,
									Type:  "alert.cleared",
									Payload: &guildhallv1.Event_AlertCleared{
										AlertCleared: &guildhallv1.AlertPayload{
											By: "system",
											Alert: &guildhallv1.Alert{
												Id:         "alt_02",
												Kind:       "hub_memory_pressure",
												Severity:   guildhallv1.AlertSeverity_ALERT_SEVERITY_WARNING,
												State:      guildhallv1.AlertState_ALERT_STATE_RESOLVED,
												ResolvedBy: &guildhallv1.MemberRef{MemberId: "system", Name: "System"},
												ResolvedAt: i64(baseTS + 7300),
											},
											OpenCounts: &guildhallv1.AlertCounts{},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   12,
									At:    baseTS + 7500,
									Type:  "onduty.changed",
									Payload: &guildhallv1.Event_OndutyChanged{
										OndutyChanged: &guildhallv1.OnDutyChanged{
											RosterId: "rst_01",
											OnDuty: &guildhallv1.OnDutyNow{
												Primary:          &guildhallv1.OnDutyPerson{MemberId: admin2.MemberId, Name: admin2.Name, Until: baseTS + 604800000},
												Backup:           &guildhallv1.OnDutyPerson{MemberId: admin1.MemberId, Name: admin1.Name, Until: baseTS + 604800000},
												RosterConfigured: true,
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
				comment: "Guard level, build node online, two-person request confirmed, member lifecycle, and handover completed",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: "hub",
									Seq:   13,
									At:    baseTS + 8000,
									Type:  "hub.guard",
									Payload: &guildhallv1.Event_HubGuard{
										HubGuard: &guildhallv1.HubGuard{Guard: "memory", Level: "warn", Detail: "swap 3.1 GiB"},
									},
								},
								{
									Topic: "hub",
									Seq:   14,
									At:    baseTS + 8100,
									Type:  "node.state",
									Payload: &guildhallv1.Event_NodeState{
										NodeState: &guildhallv1.NodeStatePayload{
											Node: &guildhallv1.BuildNode{
												Id:             "nod_01",
												Name:           "Lin's Mac Studio",
												Os:             guildhallv1.NodeOs_NODE_OS_MACOS,
												Arch:           "arm64",
												Owner:          admin1,
												State:          guildhallv1.NodeState_NODE_STATE_ONLINE,
												Capabilities:   []string{"os:macos", "xcode:16.2"},
												PinnedKinds:    []guildhallv1.JobKind{guildhallv1.JobKind_JOB_KIND_PACKAGE},
												TrustedSigning: true,
												Enabled:        true,
												CreatedAt:      baseTS,
											},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   15,
									At:    baseTS + 8200,
									Type:  "twoperson.requested",
									Payload: &guildhallv1.Event_TwopersonRequested{
										TwopersonRequested: &guildhallv1.TwoPersonPayload{
											Request: &guildhallv1.TwoPersonRequest{
												Id:              "tp_01",
												Action:          guildhallv1.TwoPersonAction_TWO_PERSON_ACTION_GRANT_SUPER_ADMIN,
												Target:          admin2.MemberId,
												Summary:         "Grant super_admin to Chen",
												Initiator:       admin1,
												InitiatedAt:     baseTS + 8200,
												ExpiresAt:       baseTS + 86400000,
												NeedsSuperAdmin: true,
												State:           guildhallv1.TwoPersonState_TWO_PERSON_STATE_PENDING,
											},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   16,
									At:    baseTS + 8500,
									Type:  "twoperson.confirmed",
									Payload: &guildhallv1.Event_TwopersonConfirmed{
										TwopersonConfirmed: &guildhallv1.TwoPersonPayload{
											Request: &guildhallv1.TwoPersonRequest{
												Id:    "tp_01",
												State: guildhallv1.TwoPersonState_TWO_PERSON_STATE_CONFIRMED,
											},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   17,
									At:    baseTS + 8700,
									Type:  "member.provisioned",
									Payload: &guildhallv1.Event_MemberProvisioned{
										MemberProvisioned: &guildhallv1.MemberPayload{
											By: admin1.MemberId,
											Member: &guildhallv1.Member{
												Id:            "mem_01J00000000000000000000009",
												Name:          "Zhao",
												Status:        guildhallv1.MemberStatus_MEMBER_STATUS_INVITED,
												Language:      "zh-Hans",
												ProvisionedBy: admin1.MemberId,
												ProvisionedAt: i64(baseTS + 8700),
												Version:       1,
											},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   18,
									At:    baseTS + 8900,
									Type:  "member.deactivated",
									Payload: &guildhallv1.Event_MemberDeactivated{
										MemberDeactivated: &guildhallv1.MemberPayload{
											By: admin1.MemberId,
											Member: &guildhallv1.Member{
												Id:            "mem_01J00000000000000000000009",
												Name:          "Zhao",
												Status:        guildhallv1.MemberStatus_MEMBER_STATUS_DEACTIVATED,
												Language:      "zh-Hans",
												ProvisionedBy: admin1.MemberId,
												ProvisionedAt: i64(baseTS + 8700),
												DeactivatedBy: admin1.MemberId,
												DeactivatedAt: i64(baseTS + 8900),
												Version:       2,
											},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   19,
									At:    baseTS + 9000,
									Type:  "handover.started",
									Payload: &guildhallv1.Event_HandoverStarted{
										HandoverStarted: &guildhallv1.HandoverPayload{
											HandoverId: "hnd_01",
											MemberId:   "mem_01J00000000000000000000009",
											OpenItems:  1,
											Item: &guildhallv1.HandoverItem{
												Id:         "hi_01",
												HandoverId: "hnd_01",
												Kind:       guildhallv1.HandoverItemKind_HANDOVER_ITEM_KIND_AUTOMATION,
												Ref:        "aut_01",
												Summary:    "Nightly changelog",
												State:      guildhallv1.HandoverItemState_HANDOVER_ITEM_STATE_TODO,
											},
										},
									},
								},
								{
									Topic: "hub",
									Seq:   20,
									At:    baseTS + 9500,
									Type:  "handover.completed",
									Payload: &guildhallv1.Event_HandoverCompleted{
										HandoverCompleted: &guildhallv1.HandoverPayload{
											HandoverId: "hnd_01",
											MemberId:   "mem_01J00000000000000000000009",
											OpenItems:  0,
											Item: &guildhallv1.HandoverItem{
												Id:         "hi_01",
												HandoverId: "hnd_01",
												Kind:       guildhallv1.HandoverItemKind_HANDOVER_ITEM_KIND_AUTOMATION,
												Ref:        "aut_01",
												Summary:    "Nightly changelog",
												State:      guildhallv1.HandoverItemState_HANDOVER_ITEM_STATE_REASSIGNED,
												ResolvedTo: admin1,
												ResolvedBy: admin1.MemberId,
												ResolvedAt: i64(baseTS + 9500),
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

func scenarioProjectUpdates() scenarioSpec {
	const (
		prjID = "prj_01J00000000000000000000001"
		topic = "project:" + prjID
	)
	return scenarioSpec{
		name:        "10_project_updates",
		description: "Project topic: snapshot with threads, backlog and daily log; thread.updated, backlog.updated (Feishu sync conflict -> resolved), board.card_moved, and dailylog.added.",
		topic:       topic,
		topicKind:   reducers.TopicProject,
		steps: []stepSpec{
			{
				comment: "Initial project snapshot",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: topic,
							Seq:   1,
							State: &guildhallv1.Snapshot_Project{
								Project: &guildhallv1.ProjectSnapshot{
									Project: &guildhallv1.Project{
										Id:             prjID,
										OrganizationId: "org_01",
										Name:           "Guild Hall Core",
										Stage:          "phase-0",
										DefaultBackend: "hermes",
										RepositoryIds:  []string{"rep_01"},
										CreatedAt:      baseTS,
										Version:        1,
									},
									Threads: []*guildhallv1.Thread{
										{
											Id:         "thr_01J00000000000000000000001",
											ProjectId:  prjID,
											Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
											Title:      "Contracts setup",
											Status:     guildhallv1.ThreadStatus_THREAD_STATUS_IDLE,
											LastSeq:    5,
											CreatedAt:  baseTS,
											UpdatedAt:  baseTS,
										},
									},
									Backlog: []*guildhallv1.BacklogItem{
										{
											Id:        "bli_01",
											ProjectId: prjID,
											Key:       "GH-10",
											Title:     "Conformance suite",
											Version:   1,
											SyncState: guildhallv1.SyncState_SYNC_STATE_SYNCED,
											UpdatedBy: "mem_01J00000000000000000000001",
											UpdatedAt: baseTS,
											Card: &guildhallv1.BoardCard{
												BacklogItemId: "bli_01",
												Column:        "todo",
												SortKey:       "a0",
												Version:       1,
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
				comment: "thread.updated updates existing thread status and adds a new thread",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: topic,
									Seq:   2,
									At:    baseTS + 1000,
									Type:  "thread.updated",
									Payload: &guildhallv1.Event_ThreadUpdated{
										ThreadUpdated: &guildhallv1.ThreadPayload{
											Thread: &guildhallv1.Thread{
												Id:         "thr_01J00000000000000000000001",
												ProjectId:  prjID,
												Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
												Title:      "Contracts setup",
												Status:     guildhallv1.ThreadStatus_THREAD_STATUS_DONE,
												LastSeq:    9,
												CreatedAt:  baseTS,
												UpdatedAt:  baseTS + 1000,
											},
										},
									},
								},
								{
									Topic: topic,
									Seq:   3,
									At:    baseTS + 1100,
									Type:  "thread.updated",
									Payload: &guildhallv1.Event_ThreadUpdated{
										ThreadUpdated: &guildhallv1.ThreadPayload{
											Thread: &guildhallv1.Thread{
												Id:         "thr_01J00000000000000000000099",
												ProjectId:  prjID,
												Visibility: guildhallv1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
												Title:      "WP-010 reducers",
												Status:     guildhallv1.ThreadStatus_THREAD_STATUS_RUNNING,
												LastSeq:    1,
												CreatedAt:  baseTS + 1100,
												UpdatedAt:  baseTS + 1100,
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
				comment: "backlog.updated reports Feishu sync conflict then board.card_moved moves card to in_progress",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic:          topic,
									Seq:            4,
									At:             baseTS + 2000,
									Type:           "backlog.updated",
									IdempotencyKey: "idem_bli_1",
									Payload: &guildhallv1.Event_BacklogUpdated{
										BacklogUpdated: &guildhallv1.BacklogPayload{
											Item: &guildhallv1.BacklogItem{
												Id:        "bli_01",
												ProjectId: prjID,
												Key:       "GH-10",
												Title:     "Conformance suite & reducers",
												Version:   2,
												SyncState: guildhallv1.SyncState_SYNC_STATE_CONFLICT,
												Conflicts: []*guildhallv1.SyncConflict{
													{Field: "title", LocalJson: `"Conformance suite & reducers"`, RemoteJson: `"Conformance suite v6"`, BaseJson: `"Conformance suite"`},
												},
												UpdatedBy: "mem_01J00000000000000000000001",
												UpdatedAt: baseTS + 2000,
												Card: &guildhallv1.BoardCard{
													BacklogItemId: "bli_01",
													Column:        "todo",
													SortKey:       "a0",
													Version:       1,
												},
											},
										},
									},
								},
								{
									Topic:          topic,
									Seq:            5,
									At:             baseTS + 2500,
									Type:           "board.card_moved",
									IdempotencyKey: "idem_move_1",
									Payload: &guildhallv1.Event_BoardCardMoved{
										BoardCardMoved: &guildhallv1.BoardCardPayload{
											Card: &guildhallv1.BoardCard{
												BacklogItemId: "bli_01",
												Column:        "in_progress",
												SortKey:       "b0",
												Version:       2,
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
				comment: "dailylog.added appends a project daily log entry",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: topic,
							Seq:   6,
							At:    baseTS + 3000,
							Type:  "dailylog.added",
							Payload: &guildhallv1.Event_DailylogAdded{
								DailylogAdded: &guildhallv1.DailyLogPayload{
									Entry: &guildhallv1.DailyLogEntry{
										Id:        "dle_01",
										ProjectId: prjID,
										Day:       "2026-12-13",
										Kind:      "commit",
										Ref:       "a1b2c3d",
										Body:      "WP-010 conformance reducers and 14 seed scenarios",
										At:        baseTS + 3000,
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

func scenarioMeNotificationsSigningCard() scenarioSpec {
	const memID = "mem_01J00000000000000000000001"
	return scenarioSpec{
		name:        "11_me_notifications_signing_card",
		description: "Me topic: snapshot with acknowledged privacy v1, notification added/read unread counter, signing.card addressed to release manager, privacy.notice_published moving needs_ack true -> privacy.acked false, role.granted setting needs_member_refresh, alert.routed, ownership.transfer_started, diagnostics.changed, and flags.changed.",
		topic:       "me",
		topicKind:   reducers.TopicMe,
		steps: []stepSpec{
			{
				comment: "Initial me snapshot with privacy v1 already acknowledged",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "me",
							Seq:   1,
							State: &guildhallv1.Snapshot_Me{
								Me: &guildhallv1.MeSnapshot{
									Member: &guildhallv1.Member{
										Id:       memID,
										Name:     "Lin",
										Status:   guildhallv1.MemberStatus_MEMBER_STATUS_ACTIVE,
										Language: "zh-Hans",
										Roles: []*guildhallv1.RoleGrant{
											{
												MemberId:  memID,
												Role:      guildhallv1.Role_ROLE_RELEASE_MANAGER,
												Scope:     "all",
												GrantedBy: "mem_01J00000000000000000000000",
												GrantedAt: baseTS,
												GrantId:   memID + "|ROLE_RELEASE_MANAGER|all",
											},
										},
									},
									Unread: 0,
									Privacy: &guildhallv1.PrivacyState{
										CurrentVersion: 1,
										AckedVersion:   1,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "New unread notification arrives -> unread increments to 1",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "me",
							Seq:   2,
							At:    baseTS + 1000,
							Type:  "notification.added",
							Payload: &guildhallv1.Event_NotificationAdded{
								NotificationAdded: &guildhallv1.NotificationPayload{
									Notification: &guildhallv1.Notification{
										Id:       "ntf_01",
										Kind:     "signoff",
										Ref:      "so_01",
										State:    guildhallv1.NotificationState_NOTIFICATION_STATE_UNREAD,
										At:       baseTS + 1000,
										TitleKey: "notification.signoff.title",
										Params:   map[string]string{"app": "ios-main", "version": "1.2.0"},
										Link:     "guildhall://thread/thr_01J00000000000000000000003",
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "signing.card arrives for release manager sign-off (R16)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "me",
							Seq:   3,
							At:    baseTS + 1100,
							Type:  "signing.card",
							Payload: &guildhallv1.Event_SigningCard{
								SigningCard: &guildhallv1.SignOffPayload{
									Request: &guildhallv1.SignOffRequest{
										RequestId:       "so_01",
										JobId:           "job_01J00000000000000000000010",
										ThreadId:        "thr_01J00000000000000000000003",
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
					},
				},
			},
			{
				comment: "Notification marked READ -> unread drops back to 0",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "me",
							Seq:   4,
							At:    baseTS + 2000,
							Type:  "notification.updated",
							Payload: &guildhallv1.Event_NotificationUpdated{
								NotificationUpdated: &guildhallv1.NotificationPayload{
									Notification: &guildhallv1.Notification{
										Id:       "ntf_01",
										Kind:     "signoff",
										Ref:      "so_01",
										State:    guildhallv1.NotificationState_NOTIFICATION_STATE_READ,
										At:       baseTS + 1000,
										TitleKey: "notification.signoff.title",
										Params:   map[string]string{"app": "ios-main", "version": "1.2.0"},
										Link:     "guildhall://thread/thr_01J00000000000000000000003",
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "privacy.notice_published v2 triggers privacy gate (needs_ack=true)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "me",
							Seq:   5,
							At:    baseTS + 3000,
							Type:  "privacy.notice_published",
							Payload: &guildhallv1.Event_PrivacyNoticePublished{
								PrivacyNoticePublished: &guildhallv1.PrivacyNoticePublished{Version: 2},
							},
						},
					},
				},
			},
			{
				comment: "Member acknowledges privacy notice v2 -> needs_ack returns to false",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "me",
							Seq:   6,
							At:    baseTS + 3500,
							Type:  "privacy.acked",
							Payload: &guildhallv1.Event_PrivacyAcked{
								PrivacyAcked: &guildhallv1.PrivacyAcked{
									MemberId: memID,
									Version:  2,
									Client:   "macos",
									DeviceId: "dev_01",
								},
							},
						},
					},
				},
			},
			{
				comment: "Role granted, alert routed, ownership transfer started, diagnostics count and feature flags updated",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: "me",
									Seq:   7,
									At:    baseTS + 4000,
									Type:  "role.granted",
									Payload: &guildhallv1.Event_RoleGranted{
										RoleGranted: &guildhallv1.RolePayload{
											By: "mem_01J00000000000000000000000",
											Grant: &guildhallv1.RoleGrant{
												MemberId:  memID,
												Role:      guildhallv1.Role_ROLE_SUPER_ADMIN,
												Scope:     "all",
												GrantedBy: "mem_01J00000000000000000000000",
												GrantedAt: baseTS + 4000,
												Reason:    "Platform backup owner",
												GrantId:   memID + "|ROLE_SUPER_ADMIN|all",
											},
										},
									},
								},
								{
									Topic: "me",
									Seq:   8,
									At:    baseTS + 4100,
									Type:  "alert.routed",
									Payload: &guildhallv1.Event_AlertRouted{
										AlertRouted: &guildhallv1.AlertRouted{AlertId: "alt_02", EscalationLevel: 1},
									},
								},
								{
									Topic: "me",
									Seq:   9,
									At:    baseTS + 4200,
									Type:  "ownership.transfer_started",
									Payload: &guildhallv1.Event_OwnershipTransferStarted{
										OwnershipTransferStarted: &guildhallv1.OwnershipPayload{
											Transfer: &guildhallv1.OwnershipTransfer{
												Id:        "owt_01",
												From:      &guildhallv1.MemberRef{MemberId: "mem_01J00000000000000000000000", Name: "Taylor"},
												To:        &guildhallv1.MemberRef{MemberId: memID, Name: "Lin"},
												StartedAt: baseTS + 4200,
												ExpiresAt: baseTS + 86404200,
												State:     guildhallv1.OwnershipTransferState_OWNERSHIP_TRANSFER_STATE_PENDING,
											},
										},
									},
								},
								{
									Topic: "me",
									Seq:   10,
									At:    baseTS + 4300,
									Type:  "diagnostics.changed",
									Payload: &guildhallv1.Event_DiagnosticsChanged{
										DiagnosticsChanged: &guildhallv1.ListChanged{Count: 3},
									},
								},
								{
									Topic: "me",
									Seq:   11,
									At:    baseTS + 4400,
									Type:  "flags.changed",
									Payload: &guildhallv1.Event_FlagsChanged{
										FlagsChanged: &guildhallv1.FlagsChanged{
											Flags: map[string]bool{"cloud_runners_beta": true, "wall_ambient_v2": false},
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

func scenarioTeamDashboard() scenarioSpec {
	return scenarioSpec{
		name:        "12_team_dashboard",
		description: "Team dashboard topic: initial TeamSnapshot, team.changed marking needs_refresh, and refreshed Snapshot with updated counts.",
		topic:       "team",
		topicKind:   reducers.TopicTeam,
		steps: []stepSpec{
			{
				comment: "Initial team snapshot for 2026-12-13",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "team",
							Seq:   1,
							State: &guildhallv1.Snapshot_Team{
								Team: &guildhallv1.TeamSnapshot{
									Date:       "2026-12-13",
									MemberIds:  []string{"mem_01J00000000000000000000001", "mem_01J00000000000000000000002"},
									ActiveNow:  2,
									TurnsToday: 14,
									JobsToday:  3,
								},
							},
						},
					},
				},
			},
			{
				comment: "team.changed signals dashboard counts changed (needs_refresh=true)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "team",
							Seq:   2,
							At:    baseTS + 60000,
							Type:  "team.changed",
							Payload: &guildhallv1.Event_TeamChanged{
								TeamChanged: &guildhallv1.TeamChanged{Date: "2026-12-13"},
							},
						},
					},
				},
			},
			{
				comment: "Updated team snapshot clears needs_refresh with refreshed counters",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "team",
							Seq:   3,
							State: &guildhallv1.Snapshot_Team{
								Team: &guildhallv1.TeamSnapshot{
									Date:       "2026-12-13",
									MemberIds:  []string{"mem_01J00000000000000000000001", "mem_01J00000000000000000000002", "mem_01J00000000000000000000003"},
									ActiveNow:  3,
									TurnsToday: 19,
									JobsToday:  5,
								},
							},
						},
					},
				},
			},
		},
	}
}

func scenarioWallModesAndPrivacy() scenarioSpec {
	sharedThreads := []*guildhallv1.WallThread{
		{
			ThreadId:          "thr_01J00000000000000000000001",
			ProjectId:         "prj_01J00000000000000000000001",
			Title:             "Add /healthz endpoint",
			Status:            "running",
			ActiveMemberNames: []string{"Lin"},
			Recent: []*guildhallv1.WallLine{
				{SenderName: "Lin", Text: "Add /healthz returning 200 OK", At: baseTS + 1000, IsAgent: false},
				{SenderName: "Hermes", Text: "Added handler and passing unit test.", At: baseTS + 2000, IsAgent: true},
			},
			UpdatedAt: baseTS + 2000,
		},
	}
	wallQueue := &guildhallv1.WallQueue{
		Length:            1,
		RunningJobId:      "job_01J00000000000000000000001",
		RunningTitle:      "Archive iOS app",
		RunningRouteLabel: "node: Lin's Mac Studio",
		LogTail:           []string{"Compiling GuildKitCore...", "Linking GuildHallMac..."},
		HeavyWindowStart:  "22:00",
		HeavyWindowEnd:    "02:00",
		HeavyWindowActive: false,
	}
	wallProjects := []*guildhallv1.WallProject{
		{ProjectId: "prj_01J00000000000000000000001", Name: "Guild Hall Core", Stage: "phase-0", OpenThreads: 3, RunningTurns: 1},
	}
	return scenarioSpec{
		name:        "13_wall_modes_and_privacy",
		description: "TV wall topic: default WALL_MODE_FULL (R51) includes shared thread recent text and build log tail (never private threads, §0.2 item 27), mode change triggers Resync(permission_changed), summary strips recent/log_tail while keeping titles, ambient strips titles, recent and log_tail.",
		topic:       "wall",
		topicKind:   reducers.TopicWall,
		steps: []stepSpec{
			{
				comment: "Snapshot with UNSPECIFIED mode defaults to WALL_MODE_FULL (R51) showing shared threads only",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "wall",
							Seq:   1,
							State: &guildhallv1.Snapshot_Wall{
								Wall: &guildhallv1.WallSnapshot{
									Mode:        guildhallv1.WallMode_WALL_MODE_UNSPECIFIED,
									Scope:       "all",
									Threads:     sharedThreads,
									Queue:       wallQueue,
									Projects:    wallProjects,
									GeneratedAt: baseTS + 2000,
									Language:    "zh-Hans",
								},
							},
						},
					},
				},
			},
			{
				comment: "wall.updated in WALL_MODE_FULL updates queue with manual run_now attribution",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "wall",
							Seq:   2,
							At:    baseTS + 5000,
							Type:  "wall.updated",
							Payload: &guildhallv1.Event_WallUpdated{
								WallUpdated: &guildhallv1.WallSnapshot{
									Mode:    guildhallv1.WallMode_WALL_MODE_FULL,
									Scope:   "all",
									Threads: sharedThreads,
									Queue: &guildhallv1.WallQueue{
										Length:            1,
										RunningJobId:      "job_01J00000000000000000000001",
										RunningTitle:      "Archive iOS app",
										RunningRouteLabel: "hub",
										LogTail:           []string{"Archive succeeded"},
										HeavyWindowStart:  "22:00",
										HeavyWindowEnd:    "02:00",
										HeavyWindowActive: true,
										RunNowByName:      "Lin",
										RunNowAt:          i64(baseTS + 4500),
									},
									Projects:    wallProjects,
									GeneratedAt: baseTS + 5000,
									Language:    "zh-Hans",
								},
							},
						},
					},
				},
			},
			{
				comment: "Admin changes wall mode to SUMMARY -> hub sends Resync(permission_changed) per C2",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Resync{
						Resync: &guildhallv1.Resync{
							Topic:  "wall",
							Reason: "permission_changed",
						},
					},
				},
			},
			{
				comment: "Wall reconnects and receives WALL_MODE_SUMMARY snapshot (recent[] and log_tail[] strictly empty)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "wall",
							Seq:   3,
							State: &guildhallv1.Snapshot_Wall{
								Wall: &guildhallv1.WallSnapshot{
									Mode:        guildhallv1.WallMode_WALL_MODE_SUMMARY,
									Scope:       "all",
									Threads:     sharedThreads,
									Queue:       wallQueue,
									Projects:    wallProjects,
									GeneratedAt: baseTS + 6000,
									Language:    "zh-Hans",
								},
							},
						},
					},
				},
			},
			{
				comment: "Wall mode changes to AMBIENT -> hub sends Resync(permission_changed)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Resync{
						Resync: &guildhallv1.Resync{
							Topic:  "wall",
							Reason: "permission_changed",
						},
					},
				},
			},
			{
				comment: "Wall reconnects and receives WALL_MODE_AMBIENT snapshot (no titles, recent[], or log_tail[])",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "wall",
							Seq:   4,
							State: &guildhallv1.Snapshot_Wall{
								Wall: &guildhallv1.WallSnapshot{
									Mode:        guildhallv1.WallMode_WALL_MODE_AMBIENT,
									Scope:       "all",
									Threads:     sharedThreads,
									Queue:       wallQueue,
									Projects:    wallProjects,
									GeneratedAt: baseTS + 7000,
									Language:    "zh-Hans",
								},
							},
						},
					},
				},
			},
		},
	}
}

func scenarioSigningTopic() scenarioSpec {
	return scenarioSpec{
		name:        "14_signing_topic",
		description: "Signing topic (R16, ADR 0014): SigningSnapshot with devinfo pin and credential expiries, signing.event decrypt/cleanup record, and signing.expiry_alert updating Apple cert warning and Windows informational state.",
		topic:       "signing",
		topicKind:   reducers.TopicSigning,
		steps: []stepSpec{
			{
				comment: "Initial signing snapshot",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Snapshot{
						Snapshot: &guildhallv1.Snapshot{
							Topic: "signing",
							Seq:   1,
							State: &guildhallv1.Snapshot_Signing{
								Signing: &guildhallv1.SigningSnapshot{
									Pin: &guildhallv1.DevinfoPin{
										CommitSha:   "8a7f9c1234567890abcdef1234567890abcdef12",
										PinnedBy:    &guildhallv1.MemberRef{MemberId: "mem_01J00000000000000000000001", Name: "Lin"},
										PinnedAt:    baseTS,
										VerifyJobId: "job_01J00000000000000000000090",
									},
									Expiries: []*guildhallv1.CredentialExpiry{
										{
											Id:        "exp_apple_dist",
											Kind:      "apple_distribution_cert",
											Path:      "apple/certs/dist.cer.sops",
											AppKey:    "ios-main",
											Platform:  guildhallv1.AppPlatform_APP_PLATFORM_APPLE,
											ExpiresAt: i64(baseTS + 2592000000),
											Level:     guildhallv1.ExpiryLevel_EXPIRY_LEVEL_OK,
										},
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "signing.event logs a release signing job decrypt and cleanup (never secrets)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Event{
						Event: &guildhallv1.Event{
							Topic: "signing",
							Seq:   2,
							At:    baseTS + 1000,
							Type:  "signing.event",
							Payload: &guildhallv1.Event_SigningEvent{
								SigningEvent: &guildhallv1.SigningEventPayload{
									Event: &guildhallv1.SigningEvent{
										Id:        "sev_01",
										JobId:     "job_01J00000000000000000000010",
										Initiator: &guildhallv1.MemberRef{MemberId: "mem_01J00000000000000000000001", Name: "Lin"},
										CommitSha: "8a7f9c1234567890abcdef1234567890abcdef12",
										Files:     []string{"apple/certs/dist.p12.sops", "apple/profiles/ios-main.mobileprovision.sops"},
										Purpose:   "release",
										Result:    "cleaned_up",
										At:        baseTS + 1000,
									},
								},
							},
						},
					},
				},
			},
			{
				comment: "signing.expiry_alert escalates Apple cert to WARNING and records Windows none provider as INFORMATIONAL (R45)",
				frame: &guildhallv1.ServerFrame{
					Frame: &guildhallv1.ServerFrame_Batch{
						Batch: &guildhallv1.Batch{
							Events: []*guildhallv1.Event{
								{
									Topic: "signing",
									Seq:   3,
									At:    baseTS + 2000,
									Type:  "signing.expiry_alert",
									Payload: &guildhallv1.Event_SigningExpiryAlert{
										SigningExpiryAlert: &guildhallv1.SigningExpiryAlert{
											Credential: &guildhallv1.CredentialExpiry{
												Id:        "exp_apple_dist",
												Kind:      "apple_distribution_cert",
												Path:      "apple/certs/dist.cer.sops",
												AppKey:    "ios-main",
												Platform:  guildhallv1.AppPlatform_APP_PLATFORM_APPLE,
												ExpiresAt: i64(baseTS + 1209600000),
												Level:     guildhallv1.ExpiryLevel_EXPIRY_LEVEL_WARNING,
											},
										},
									},
								},
								{
									Topic: "signing",
									Seq:   4,
									At:    baseTS + 2100,
									Type:  "signing.expiry_alert",
									Payload: &guildhallv1.Event_SigningExpiryAlert{
										SigningExpiryAlert: &guildhallv1.SigningExpiryAlert{
											Credential: &guildhallv1.CredentialExpiry{
												Id:        "exp_win_none",
												Kind:      "windows_signing_cert",
												Path:      "",
												AppKey:    "guildhall-win",
												Platform:  guildhallv1.AppPlatform_APP_PLATFORM_WINDOWS,
												ExpiresAt: nil,
												Level:     guildhallv1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL,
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
