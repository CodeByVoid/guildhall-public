package reducers_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func conformanceDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Clean(filepath.Join("..", "..", "..", "..", "contracts", "conformance"))
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("conformance dir %s not accessible: %v", dir, err)
	}
	return dir
}

func TestSchemaJSONValid(t *testing.T) {
	path := filepath.Join(conformanceDir(t), "schema.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read schema.json: %v", err)
	}
	var schema struct {
		Schema     string                     `json:"$schema"`
		ID         string                     `json:"$id"`
		Type       string                     `json:"type"`
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
		Defs       map[string]json.RawMessage `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("schema.json is not valid JSON: %v", err)
	}
	if schema.Schema != "https://json-schema.org/draft/2020-12/schema" {
		t.Errorf("$schema = %q, want draft/2020-12", schema.Schema)
	}
	if schema.Type != "object" {
		t.Errorf("top-level type = %q, want object", schema.Type)
	}
	for _, req := range []string{"topic", "topic_kind", "frames"} {
		found := false
		for _, r := range schema.Required {
			if r == req {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("schema.json required missing %q", req)
		}
	}
	var topicKindProp struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(schema.Properties["topic_kind"], &topicKindProp); err != nil {
		t.Fatalf("decode topic_kind property: %v", err)
	}
	enumSet := make(map[string]bool, len(topicKindProp.Enum))
	for _, v := range topicKindProp.Enum {
		enumSet[v] = true
	}
	for _, k := range reducers.AllTopicKinds {
		if !enumSet[string(k)] {
			t.Errorf("schema.json topic_kind.enum missing %q", k)
		}
		defKey := string(k) + "State"
		if _, ok := schema.Defs[defKey]; !ok {
			t.Errorf("schema.json $defs missing %q", defKey)
		}
	}
}

func TestSeedFixturesConformance(t *testing.T) {
	dir := conformanceDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read conformance dir: %v", err)
	}
	coveredKinds := make(map[reducers.TopicKind]int)
	fixtureCount := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || entry.Name() == "schema.json" {
			continue
		}
		fixtureCount++
		path := filepath.Join(dir, entry.Name())
		t.Run(entry.Name(), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if err := reducers.ValidateFixtureJSON(raw); err != nil {
				t.Fatalf("schema validation failed: %v", err)
			}
			fix, err := reducers.LoadFixture(path)
			if err != nil {
				t.Fatalf("load fixture: %v", err)
			}
			wantStem := strings.TrimSuffix(entry.Name(), ".json")
			if fix.Name != wantStem {
				t.Errorf("fixture name %q != filename stem %q", fix.Name, wantStem)
			}
			if err := reducers.ReplayFixture(fix); err != nil {
				t.Fatalf("replay failed: %v", err)
			}
			coveredKinds[fix.TopicKind]++
		})
	}
	if fixtureCount < 12 {
		t.Errorf("found %d conformance seed files, want at least 12 (WP-010)", fixtureCount)
	}
	for _, k := range reducers.AllTopicKinds {
		if coveredKinds[k] == 0 {
			t.Errorf("no conformance seed fixture covers topic kind %q", k)
		}
	}
}

func TestAllProtoEventPayloadCasesCovered(t *testing.T) {
	evDesc := (&guildhallv1.Event{}).ProtoReflect().Descriptor()
	payloadOneof := evDesc.Oneofs().ByName("payload")
	if payloadOneof == nil {
		t.Fatal("guildhall.v1.Event missing payload oneof")
	}

	topics := []struct {
		kind  reducers.TopicKind
		topic string
	}{
		{reducers.TopicThread, "thread:thr_cov"},
		{reducers.TopicProject, "project:prj_cov"},
		{reducers.TopicMe, "me"},
		{reducers.TopicBuildq, "buildq"},
		{reducers.TopicJob, "job:job_cov"},
		{reducers.TopicHub, "hub"},
		{reducers.TopicTeam, "team"},
		{reducers.TopicWall, "wall"},
		{reducers.TopicSigning, "signing"},
	}

	fields := payloadOneof.Fields()
	if fields.Len() == 0 {
		t.Fatal("payload oneof has 0 fields")
	}

	var unhandled []string
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		handled := false
		for _, tc := range topics {
			ev := &guildhallv1.Event{
				Topic: tc.topic,
				Seq:   1,
				At:    1797120000000,
				Type:  strings.ReplaceAll(string(fd.Name()), "_", "."),
			}
			msgRef := ev.ProtoReflect()
			msgRef.Set(fd, protoreflect.ValueOfMessage(msgRef.NewField(fd).Message()))

			st, err := reducers.NewInitialState(tc.kind, tc.topic)
			if err != nil {
				t.Fatalf("init %s: %v", tc.kind, err)
			}
			next, err := reducers.Reduce(st, &guildhallv1.ServerFrame{
				Frame: &guildhallv1.ServerFrame_Event{Event: ev},
			})
			if err != nil {
				t.Fatalf("reduce %s for %s: %v", tc.kind, fd.Name(), err)
			}
			if next.ProtocolBase().LastOutcome == reducers.OutcomeApplied {
				handled = true
				break
			}
		}
		if !handled {
			unhandled = append(unhandled, string(fd.Name()))
		}
	}
	if len(unhandled) > 0 {
		t.Errorf("unhandled Event.payload cases (%d of %d): %v", len(unhandled), fields.Len(), unhandled)
	}
	t.Logf("verified all %d Event.payload oneof cases are handled by reference reducers", fields.Len())
}

func TestReducersImmutable(t *testing.T) {
	dir := conformanceDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || entry.Name() == "schema.json" {
			continue
		}
		fix, err := reducers.LoadFixture(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("load %s: %v", entry.Name(), err)
		}
		state, err := reducers.NewInitialState(fix.TopicKind, fix.Topic)
		if err != nil {
			t.Fatalf("init %s: %v", entry.Name(), err)
		}
		for _, step := range fix.Frames {
			beforeJSON, err := reducers.MarshalCanonicalJSON(state)
			if err != nil {
				t.Fatalf("%s step %d marshal before: %v", fix.Name, step.Step, err)
			}
			frame, err := reducers.UnmarshalFrameProtoJSON(step.Frame)
			if err != nil {
				t.Fatalf("%s step %d decode: %v", fix.Name, step.Step, err)
			}
			next, err := reducers.Reduce(state, frame)
			if err != nil {
				t.Fatalf("%s step %d reduce: %v", fix.Name, step.Step, err)
			}
			afterBeforeJSON, err := reducers.MarshalCanonicalJSON(state)
			if err != nil {
				t.Fatalf("%s step %d marshal before-again: %v", fix.Name, step.Step, err)
			}
			if !bytes.Equal(beforeJSON, afterBeforeJSON) {
				t.Fatalf("%s step %d mutated previous state!\nwas: %s\nnow: %s",
					fix.Name, step.Step, string(beforeJSON), string(afterBeforeJSON))
			}
			state = next
		}
	}
}

func TestHeaderIndicatorPriorityOrder(t *testing.T) {
	// Dev Plan §2.7 / Master Plan C2:
	// HUB_UNREACHABLE > ON_BATTERY > MEMORY_PRESSURE > DISK_LOW > QUEUE_PAUSED > WINDOW_ACTIVE
	status := &reducers.HubStatusState{
		Degraded: []reducers.DegradedReasonState{
			{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE.String()},
			{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED.String()},
			{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_DISK_LOW.String()},
			{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE.String()},
		},
		AffectsMe: []string{
			guildhallv1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE.String(),
			guildhallv1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE.String(),
		},
	}
	ind := reducers.DeriveHeaderIndicator(status)
	if !ind.Visible {
		t.Fatal("expected indicator visible")
	}
	if ind.PrimaryKind != guildhallv1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE.String() {
		t.Errorf("PrimaryKind = %q, want MEMORY_PRESSURE", ind.PrimaryKind)
	}
	if ind.ExtraCount != 3 {
		t.Errorf("ExtraCount = %d, want 3", ind.ExtraCount)
	}
	if len(ind.AffectsMe) != 2 || ind.AffectsMe[0] != guildhallv1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE.String() {
		t.Errorf("AffectsMe = %v, want MEMORY_PRESSURE first", ind.AffectsMe)
	}

	// Adding HUB_UNREACHABLE outranks ON_BATTERY and everything else.
	status.Degraded = append(status.Degraded,
		reducers.DegradedReasonState{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_ON_BATTERY.String()},
		reducers.DegradedReasonState{Kind: guildhallv1.DegradedKind_DEGRADED_KIND_HUB_UNREACHABLE.String()},
	)
	ind2 := reducers.DeriveHeaderIndicator(status)
	if ind2.PrimaryKind != guildhallv1.DegradedKind_DEGRADED_KIND_HUB_UNREACHABLE.String() {
		t.Errorf("PrimaryKind = %q, want HUB_UNREACHABLE", ind2.PrimaryKind)
	}
	if ind2.ExtraCount != 5 {
		t.Errorf("ExtraCount = %d, want 5", ind2.ExtraCount)
	}

	// Healthy status hides indicator.
	healthy := reducers.DeriveHeaderIndicator(&reducers.HubStatusState{})
	if healthy.Visible || healthy.PrimaryKind != "" || healthy.ExtraCount != 0 {
		t.Errorf("healthy indicator = %+v, want hidden", healthy)
	}
}

func TestBatchStopsOnMidBatchGap(t *testing.T) {
	topic := "thread:thr_batch_gap"
	st := reducers.NewThreadState(topic)
	st = reducers.ReduceThread(st, &guildhallv1.ServerFrame{
		Frame: &guildhallv1.ServerFrame_Snapshot{
			Snapshot: &guildhallv1.Snapshot{
				Topic: topic,
				Seq:   1,
				State: &guildhallv1.Snapshot_Thread{
					Thread: &guildhallv1.ThreadSnapshot{
						Thread: &guildhallv1.Thread{Id: "thr_batch_gap", Title: "Start"},
					},
				},
			},
		},
	})
	// Batch has seq 2 (valid), seq 4 (gap!), seq 5 (must not apply).
	st = reducers.ReduceThread(st, &guildhallv1.ServerFrame{
		Frame: &guildhallv1.ServerFrame_Batch{
			Batch: &guildhallv1.Batch{
				Events: []*guildhallv1.Event{
					{
						Topic: topic, Seq: 2, At: 100, Type: "thread.renamed",
						Payload: &guildhallv1.Event_ThreadRenamed{
							ThreadRenamed: &guildhallv1.ThreadPayload{Thread: &guildhallv1.Thread{Id: "thr_batch_gap", Title: "At 2"}},
						},
					},
					{
						Topic: topic, Seq: 4, At: 200, Type: "thread.renamed",
						Payload: &guildhallv1.Event_ThreadRenamed{
							ThreadRenamed: &guildhallv1.ThreadPayload{Thread: &guildhallv1.Thread{Id: "thr_batch_gap", Title: "At 4"}},
						},
					},
					{
						Topic: topic, Seq: 5, At: 300, Type: "thread.renamed",
						Payload: &guildhallv1.Event_ThreadRenamed{
							ThreadRenamed: &guildhallv1.ThreadPayload{Thread: &guildhallv1.Thread{Id: "thr_batch_gap", Title: "At 5"}},
						},
					},
				},
			},
		},
	})
	if st.LastSeq != 2 {
		t.Errorf("LastSeq = %d, want 2", st.LastSeq)
	}
	if st.Thread.Title != "At 2" {
		t.Errorf("Title = %q, want %q", st.Thread.Title, "At 2")
	}
	if !st.NeedsResync || st.ResyncReason != "gap" || st.ResyncFromSeq != 2 || st.LastOutcome != reducers.OutcomeGap {
		t.Errorf("unexpected gap state: %+v", st.BaseState)
	}
}

func TestWrongTopicAndNilFramesIgnored(t *testing.T) {
	st := reducers.NewThreadState("thread:thr_a")
	st = reducers.ReduceThread(st, nil)
	if st.LastOutcome != reducers.OutcomeIgnored {
		t.Errorf("nil frame outcome = %q, want ignored", st.LastOutcome)
	}
	st = reducers.ReduceThread(st, &guildhallv1.ServerFrame{
		Frame: &guildhallv1.ServerFrame_Event{
			Event: &guildhallv1.Event{Topic: "thread:thr_other", Seq: 1, Type: "thread.renamed"},
		},
	})
	if st.LastOutcome != reducers.OutcomeIgnoredTopic || st.LastSeq != 0 {
		t.Errorf("wrong topic outcome = %q seq = %d", st.LastOutcome, st.LastSeq)
	}
}

func TestWallModePrivacyAndDefaults(t *testing.T) {
	snap := func(mode guildhallv1.WallMode, seq int64) *guildhallv1.ServerFrame {
		return &guildhallv1.ServerFrame{
			Frame: &guildhallv1.ServerFrame_Snapshot{
				Snapshot: &guildhallv1.Snapshot{
					Topic: "wall",
					Seq:   seq,
					State: &guildhallv1.Snapshot_Wall{
						Wall: &guildhallv1.WallSnapshot{
							Mode:  mode,
							Scope: "all",
							Threads: []*guildhallv1.WallThread{
								{
									ThreadId: "thr_1",
									Title:    "Visible in full and summary",
									Recent:   []*guildhallv1.WallLine{{SenderName: "Lin", Text: "Hello", At: 1}},
								},
							},
							Queue: &guildhallv1.WallQueue{
								Length:  1,
								LogTail: []string{"line 1"},
							},
						},
					},
				},
			},
		}
	}

	// Default mode (UNSPECIFIED -> FULL) preserves text & log_tail (R51).
	full := reducers.ReduceWall(reducers.NewWallState(), snap(guildhallv1.WallMode_WALL_MODE_UNSPECIFIED, 1))
	if full.Mode != guildhallv1.WallMode_WALL_MODE_FULL.String() {
		t.Fatalf("default wall mode = %q, want WALL_MODE_FULL", full.Mode)
	}
	if len(full.Threads[0].Recent) != 1 || len(full.Queue.LogTail) != 1 {
		t.Fatalf("FULL mode must keep recent and log_tail")
	}

	// SUMMARY strips recent and log_tail while keeping title.
	summary := reducers.ReduceWall(full, snap(guildhallv1.WallMode_WALL_MODE_SUMMARY, 2))
	if len(summary.Threads[0].Recent) != 0 || len(summary.Queue.LogTail) != 0 {
		t.Fatalf("SUMMARY mode leaked recent or log_tail")
	}
	if summary.Threads[0].Title == "" {
		t.Fatalf("SUMMARY mode should keep thread title")
	}

	// AMBIENT strips title, recent and log_tail.
	ambient := reducers.ReduceWall(summary, snap(guildhallv1.WallMode_WALL_MODE_AMBIENT, 3))
	if ambient.Threads[0].Title != "" || len(ambient.Threads[0].Recent) != 0 || len(ambient.Queue.LogTail) != 0 {
		t.Fatalf("AMBIENT mode leaked title, recent or log_tail: %+v", ambient)
	}
}
