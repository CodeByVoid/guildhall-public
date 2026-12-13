package stream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

var (
	payloadFieldsByName map[string]protoreflect.FieldDescriptor
	protoJSONMarshal    = protojson.MarshalOptions{
		UseProtoNames:   false,
		UseEnumNumbers:  false,
		EmitUnpopulated: false,
	}
	protoJSONUnmarshal = protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
)

func init() {
	evDesc := (&v1.Event{}).ProtoReflect().Descriptor()
	oneof := evDesc.Oneofs().ByName("payload")
	fields := oneof.Fields()
	payloadFieldsByName = make(map[string]protoreflect.FieldDescriptor, fields.Len())
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		payloadFieldsByName[string(fd.Name())] = fd
	}
}

func lookupPayloadField(eventType string) (protoreflect.FieldDescriptor, bool) {
	if eventType == "" {
		return nil, false
	}
	fd, ok := payloadFieldsByName[strings.ReplaceAll(eventType, ".", "_")]
	return fd, ok
}

// wireTopicOf maps an internal storage topic (such as "me:mem_01...") to the wire topic ("me").
func wireTopicOf(internalTopic string) string {
	if strings.HasPrefix(internalTopic, "me:") {
		return "me"
	}
	if strings.HasPrefix(internalTopic, "wall:") {
		return "wall"
	}
	return internalTopic
}

// internalTopicFor resolves a client wire topic to its storage/routing topic key.
func internalTopicFor(sub Subscriber, wireTopic string) (string, reducers.TopicKind, bool) {
	kind, ok := reducers.TopicKindOf(wireTopic)
	if !ok {
		return "", "", false
	}
	if kind == reducers.TopicMe {
		if sub.IsWall || sub.MemberID == "" {
			return "", "", false
		}
		return "me:" + sub.MemberID, kind, true
	}
	return wireTopic, kind, true
}

// isCoalescableEvent reports whether (kind, eventType) should be coalesced into 50 ms Batch frames
// (Dev Plan §3.4, Master Plan C2).
func isCoalescableEvent(kind reducers.TopicKind, eventType string) bool {
	if kind != reducers.TopicThread {
		return false
	}
	return eventType == "agent.text.delta" || eventType == "agent.terminal.output"
}

// EncodeEvent serializes an Event's payload (and optional idempotency key) into the compact
// protobuf representation stored in SQLite `event.payload`.
func EncodeEvent(ev *v1.Event) ([]byte, error) {
	if ev == nil {
		return []byte{}, nil
	}
	slim := proto.Clone(ev).(*v1.Event)
	slim.Topic = ""
	slim.Seq = 0
	slim.At = 0
	slim.Type = ""
	raw, err := proto.Marshal(slim)
	if err != nil {
		return nil, fmt.Errorf("stream: marshal event payload: %w", err)
	}
	return raw, nil
}

// EncodePayload wraps a typed protobuf payload message (matching eventType per ADR 0014) into the
// canonical `event.payload` BLOB representation.
func EncodePayload(eventType string, msg proto.Message, idempotencyKey string) ([]byte, error) {
	ev := &v1.Event{
		IdempotencyKey: idempotencyKey,
	}
	if msg != nil {
		fd, ok := lookupPayloadField(eventType)
		if !ok {
			return nil, fmt.Errorf("stream: unknown event type %q for typed payload %T", eventType, msg)
		}
		if msg.ProtoReflect().Descriptor().FullName() != fd.Message().FullName() {
			return nil, fmt.Errorf("stream: payload type %s does not match event %q (want %s)",
				msg.ProtoReflect().Descriptor().FullName(), eventType, fd.Message().FullName())
		}
		ev.ProtoReflect().Set(fd, protoreflect.ValueOfMessage(msg.ProtoReflect()))
	}
	return EncodeEvent(ev)
}

// marshalPayloadAny converts Go domain structs, protobuf messages, raw bytes, or maps passed to
// Publisher.Publish into stored `event.payload` bytes.
func marshalPayloadAny(eventType string, payload any) ([]byte, error) {
	if payload == nil {
		return []byte{}, nil
	}
	switch v := payload.(type) {
	case []byte:
		return append([]byte(nil), v...), nil
	case *v1.Event:
		return EncodeEvent(v)
	case proto.Message:
		return EncodePayload(eventType, v, "")
	case profile.HubProfile:
		return EncodePayload(eventType, hubProfileToPayload(v), "")
	case *profile.HubProfile:
		if v == nil {
			return []byte{}, nil
		}
		return EncodePayload(eventType, hubProfileToPayload(*v), "")
	case identity.RoleGrant:
		return EncodePayload(eventType, &v1.RolePayload{
			Grant: identity.RoleGrantToProto(v),
			By:    v.GrantedBy,
		}, "")
	case *identity.RoleGrant:
		if v == nil {
			return []byte{}, nil
		}
		return EncodePayload(eventType, &v1.RolePayload{
			Grant: identity.RoleGrantToProto(*v),
			By:    v.GrantedBy,
		}, "")
	default:
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("stream: marshal payload for %q: %w", eventType, err)
		}
		return raw, nil
	}
}

func hubProfileToPayload(hp profile.HubProfile) *v1.HubProfilePayload {
	return &v1.HubProfilePayload{
		Profile: &v1.HubProfile{
			Name:          profileNameToProto(hp.Name),
			MemoryBytes:   int64(hp.MemoryBytes), //nolint:gosec // physical RAM fits int64
			DiskClass:     string(hp.DiskClass),
			Forced:        hp.Forced,
			RestartNeeded: hp.RestartNeeded,
			DisplayName:   hp.DisplayName,
			DisplayKey:    hp.DisplayKey,
			Detected:      profileNameToProto(hp.AutoName),
		},
	}
}

func profileNameToProto(n limits.Name) v1.ProfileName {
	switch n {
	case limits.Lean:
		return v1.ProfileName_PROFILE_NAME_LEAN
	case limits.Standard:
		return v1.ProfileName_PROFILE_NAME_STANDARD
	case limits.Plus:
		return v1.ProfileName_PROFILE_NAME_PLUS
	default:
		return v1.ProfileName_PROFILE_NAME_UNSPECIFIED
	}
}

// DecodeCommittedEvent turns a committed SQLite event row into a wire *v1.Event.
// It supports:
//  1. Canonical slim protobuf `v1.Event` (from EncodeEvent / EncodePayload / Hub.Publish).
//  2. Raw protobuf payload submessage (e.g. proto.Marshal(&v1.AgentText{...})).
//  3. JSON bytes (protojson or Phase 0 domain maps from identity / recovery / mempressure / disk).
//  4. Unknown future event types (preserved with Type/Seq/At and nil Payload per Dev Plan §2.5).
func DecodeCommittedEvent(wireTopic string, ce store.CommittedEvent) *v1.Event {
	ev := &v1.Event{
		Topic: wireTopic,
		Seq:   ce.Seq,
		At:    ce.At,
		Type:  ce.Type,
	}
	raw := ce.Payload
	if len(raw) == 0 {
		return ev
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ev
	}
	// Proto3 binary never starts with '{' (0x7b = wire type 3 StartGroup, never emitted by proto3).
	if trimmed[0] == '{' {
		decodeJSONEventPayload(ev, ce.Type, trimmed)
		return ev
	}
	// Fast path: canonical slim v1.Event protobuf.
	var decoded v1.Event
	if err := proto.Unmarshal(raw, &decoded); err == nil && decoded.Payload != nil {
		decoded.Topic = wireTopic
		decoded.Seq = ce.Seq
		decoded.At = ce.At
		decoded.Type = ce.Type
		return &decoded
	}
	// Fallback: raw protobuf submessage matching eventType.
	if fd, ok := lookupPayloadField(ce.Type); ok {
		val := ev.ProtoReflect().NewField(fd)
		if err := proto.Unmarshal(raw, val.Message().Interface()); err == nil {
			ev.ProtoReflect().Set(fd, val)
		}
	}
	return ev
}

func decodeJSONEventPayload(ev *v1.Event, eventType string, raw []byte) {
	fd, ok := lookupPayloadField(eventType)
	if !ok {
		return
	}
	// Handle Phase 0 flat JSON shapes produced before proto payload encoding.
	switch eventType {
	case "hub.profile":
		var flat struct {
			Name          string `json:"name"`
			DisplayName   string `json:"display_name"`
			DisplayKey    string `json:"display_key"`
			DiskClass     string `json:"disk_class"`
			MemoryBytes   int64  `json:"memory_bytes"`
			AutoName      string `json:"auto_name"`
			Forced        bool   `json:"forced"`
			RestartNeeded bool   `json:"restart_needed"`
		}
		if err := json.Unmarshal(raw, &flat); err == nil && flat.Name != "" {
			ev.Payload = &v1.Event_HubProfile{
				HubProfile: &v1.HubProfilePayload{
					Profile: &v1.HubProfile{
						Name:          profileNameToProto(limits.Name(flat.Name)),
						MemoryBytes:   flat.MemoryBytes,
						DiskClass:     flat.DiskClass,
						Forced:        flat.Forced,
						RestartNeeded: flat.RestartNeeded,
						DisplayName:   flat.DisplayName,
						DisplayKey:    flat.DisplayKey,
						Detected:      profileNameToProto(limits.Name(flat.AutoName)),
					},
				},
			}
			return
		}
	case "role.granted", "role.revoked":
		var flat struct {
			MemberID  string `json:"member_id"`
			Role      string `json:"role"`
			Scope     string `json:"scope"`
			GrantedBy string `json:"granted_by"`
			GrantedAt int64  `json:"granted_at"`
			RevokedBy string `json:"revoked_by"`
			ExpiresAt *int64 `json:"expires_at"`
			Reason    string `json:"reason"`
		}
		if err := json.Unmarshal(raw, &flat); err == nil && flat.MemberID != "" && flat.Role != "" {
			by := flat.GrantedBy
			if by == "" {
				by = flat.RevokedBy
			}
			grant := &v1.RoleGrant{
				MemberId:  flat.MemberID,
				Role:      identity.RoleToProto(identity.Role(flat.Role)),
				Scope:     flat.Scope,
				GrantedBy: flat.GrantedBy,
				GrantedAt: flat.GrantedAt,
				Reason:    flat.Reason,
				GrantId:   identity.FormatGrantID(flat.MemberID, identity.Role(flat.Role), flat.Scope),
			}
			if flat.ExpiresAt != nil {
				grant.ExpiresAt = proto.Int64(*flat.ExpiresAt)
			}
			rp := &v1.RolePayload{Grant: grant, By: by}
			if eventType == "role.granted" {
				ev.Payload = &v1.Event_RoleGranted{RoleGranted: rp}
			} else {
				ev.Payload = &v1.Event_RoleRevoked{RoleRevoked: rp}
			}
			return
		}
	case "member.provisioned", "member.activated", "member.deactivated", "member.reactivated", "member.updated":
		var flat struct {
			MemberID     string `json:"member_id"`
			FeishuOpenID string `json:"feishu_open_id"`
			Name         string `json:"name"`
			Status       string `json:"status"`
			By           string `json:"by"`
		}
		if err := json.Unmarshal(raw, &flat); err == nil && flat.MemberID != "" {
			st := v1.MemberStatus_MEMBER_STATUS_UNSPECIFIED
			switch flat.Status {
			case "invited":
				st = v1.MemberStatus_MEMBER_STATUS_INVITED
			case "active":
				st = v1.MemberStatus_MEMBER_STATUS_ACTIVE
			case "deactivated":
				st = v1.MemberStatus_MEMBER_STATUS_DEACTIVATED
			default:
				switch eventType {
				case "member.activated", "member.reactivated":
					st = v1.MemberStatus_MEMBER_STATUS_ACTIVE
				case "member.deactivated":
					st = v1.MemberStatus_MEMBER_STATUS_DEACTIVATED
				}
			}
			mp := &v1.MemberPayload{
				Member: &v1.Member{
					Id:           flat.MemberID,
					FeishuOpenId: flat.FeishuOpenID,
					Name:         flat.Name,
					Status:       st,
				},
				By: flat.By,
			}
			ev.ProtoReflect().Set(fd, protoreflect.ValueOfMessage(mp.ProtoReflect()))
			return
		}
	}

	// Standard protojson decode (supports both snake_case and camelCase keys with DiscardUnknown).
	val := ev.ProtoReflect().NewField(fd)
	if err := protoJSONUnmarshal.Unmarshal(raw, val.Message().Interface()); err == nil {
		ev.ProtoReflect().Set(fd, val)
	}
}

func marshalServerFrame(frame *v1.ServerFrame, useJSON bool) ([]byte, error) {
	if useJSON {
		return protoJSONMarshal.Marshal(frame)
	}
	return proto.Marshal(frame)
}

func unmarshalClientFrame(raw []byte, useJSON bool) (*v1.ClientFrame, error) {
	cf := &v1.ClientFrame{}
	if useJSON {
		if err := protoJSONUnmarshal.Unmarshal(raw, cf); err != nil {
			return nil, err
		}
		return cf, nil
	}
	if err := proto.Unmarshal(raw, cf); err != nil {
		return nil, err
	}
	return cf, nil
}

// serverFrameTypeName returns the metric label value for guildhall_stream_frames_total{type}.
func serverFrameTypeName(frame *v1.ServerFrame) string {
	if frame == nil {
		return "unknown"
	}
	switch frame.GetFrame().(type) {
	case *v1.ServerFrame_Welcome:
		return "welcome"
	case *v1.ServerFrame_Snapshot:
		return "snapshot"
	case *v1.ServerFrame_Event:
		return "event"
	case *v1.ServerFrame_Batch:
		return "batch"
	case *v1.ServerFrame_PresenceUpdate:
		return "presence_update"
	case *v1.ServerFrame_TypingUpdate:
		return "typing_update"
	case *v1.ServerFrame_Resync:
		return "resync"
	case *v1.ServerFrame_HubStatus:
		return "hub_status"
	case *v1.ServerFrame_Error:
		return "error"
	case *v1.ServerFrame_Pong:
		return "pong"
	default:
		return "unknown"
	}
}

// defaultEmptySnapshot constructs a valid empty typed Snapshot when no custom SnapshotProvider is
// registered for the topic kind.
func defaultEmptySnapshot(wireTopic string, kind reducers.TopicKind, seq int64, reason string) *v1.Snapshot {
	snap := &v1.Snapshot{
		Topic:  wireTopic,
		Seq:    seq,
		Reason: reason,
	}
	switch kind {
	case reducers.TopicThread:
		snap.State = &v1.Snapshot_Thread{Thread: &v1.ThreadSnapshot{}}
	case reducers.TopicProject:
		snap.State = &v1.Snapshot_Project{Project: &v1.ProjectSnapshot{}}
	case reducers.TopicMe:
		snap.State = &v1.Snapshot_Me{Me: &v1.MeSnapshot{}}
	case reducers.TopicBuildq:
		snap.State = &v1.Snapshot_Buildq{Buildq: &v1.BuildqSnapshot{}}
	case reducers.TopicJob:
		snap.State = &v1.Snapshot_Job{Job: &v1.JobSnapshot{}}
	case reducers.TopicHub:
		snap.State = &v1.Snapshot_Hub{Hub: &v1.HubSnapshot{}}
	case reducers.TopicTeam:
		snap.State = &v1.Snapshot_Team{Team: &v1.TeamSnapshot{}}
	case reducers.TopicWall:
		snap.State = &v1.Snapshot_Wall{Wall: &v1.WallSnapshot{}}
	case reducers.TopicSigning:
		snap.State = &v1.Snapshot_Signing{Signing: &v1.SigningSnapshot{}}
	}
	return snap
}

// degradedKindPriority matches Dev Plan §2.7 / Master Plan C2 / reducers/hub.go (lower rank wins).
func degradedKindPriority(k v1.DegradedKind) int {
	switch k {
	case v1.DegradedKind_DEGRADED_KIND_ON_BATTERY:
		return 1
	case v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE:
		return 2
	case v1.DegradedKind_DEGRADED_KIND_DISK_LOW:
		return 3
	case v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED:
		return 4
	case v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE:
		return 5
	default:
		return 99
	}
}

func degradedCodeName(k v1.DegradedKind) string {
	switch k {
	case v1.DegradedKind_DEGRADED_KIND_ON_BATTERY:
		return "on_battery"
	case v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE:
		return "memory_pressure"
	case v1.DegradedKind_DEGRADED_KIND_DISK_LOW:
		return "disk_low"
	case v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED:
		return "queue_paused"
	case v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE:
		return "exclusive_window"
	default:
		return ""
	}
}

// normalizeHubStatus clones status, strips client-only reasons (HUB_UNREACHABLE), deduplicates and
// sorts degraded reasons into canonical priority order, and stamps sent_at.
func normalizeHubStatus(in *v1.HubStatus, nowMs int64) *v1.HubStatus {
	var out *v1.HubStatus
	if in == nil {
		out = &v1.HubStatus{}
	} else {
		out = proto.Clone(in).(*v1.HubStatus)
	}
	out.SentAt = nowMs

	if len(out.Degraded) > 0 {
		byKind := make(map[v1.DegradedKind]*v1.DegradedReason, len(out.Degraded))
		for _, r := range out.Degraded {
			if r == nil {
				continue
			}
			k := r.GetKind()
			if k == v1.DegradedKind_DEGRADED_KIND_UNSPECIFIED || k == v1.DegradedKind_DEGRADED_KIND_HUB_UNREACHABLE {
				continue
			}
			prev, exists := byKind[k]
			if !exists || (r.GetSince() > 0 && (prev.GetSince() == 0 || r.GetSince() < prev.GetSince())) {
				byKind[k] = r
			}
		}
		degraded := make([]*v1.DegradedReason, 0, len(byKind))
		for _, r := range byKind {
			degraded = append(degraded, r)
		}
		slices.SortFunc(degraded, func(a, b *v1.DegradedReason) int {
			pa, pb := degradedKindPriority(a.GetKind()), degradedKindPriority(b.GetKind())
			if pa != pb {
				return pa - pb
			}
			return int(a.GetKind() - b.GetKind())
		})
		out.Degraded = degraded
	}
	return out
}

// filterHubStatusForSubscriber returns a cloned HubStatus tailored to the subscriber's role and
// affects_me slice per Dev Plan §2.4 ("HubStatus frame fields").
func filterHubStatusForSubscriber(base *v1.HubStatus, isAdmin bool, affectsMe []v1.DegradedKind, nowMs int64) *v1.HubStatus {
	out := normalizeHubStatus(base, nowMs)
	if len(affectsMe) > 0 {
		seen := make(map[v1.DegradedKind]bool, len(affectsMe))
		filtered := make([]v1.DegradedKind, 0, len(affectsMe))
		for _, k := range affectsMe {
			if k == v1.DegradedKind_DEGRADED_KIND_UNSPECIFIED || k == v1.DegradedKind_DEGRADED_KIND_HUB_UNREACHABLE || seen[k] {
				continue
			}
			seen[k] = true
			filtered = append(filtered, k)
		}
		slices.SortFunc(filtered, func(a, b v1.DegradedKind) int {
			return degradedKindPriority(a) - degradedKindPriority(b)
		})
		out.AffectsMe = filtered
	} else {
		out.AffectsMe = nil
	}

	if isAdmin {
		return out
	}

	// Redact admin-only fields for non-admin members (Dev Plan §2.4 table).
	if out.Memory != nil {
		out.Memory = &v1.MemoryStatus{
			Pressure: out.Memory.GetPressure(),
		}
	}
	if out.Disk != nil {
		out.Disk = &v1.DiskStatus{
			Level: out.Disk.GetLevel(),
		}
	}
	if out.Profile != nil {
		out.Profile = &v1.HubProfile{
			Name:        out.Profile.GetName(),
			DisplayName: out.Profile.GetDisplayName(),
			DisplayKey:  out.Profile.GetDisplayKey(),
		}
	}
	if out.Ups != nil {
		out.Ups = &v1.UpsStatus{
			OnBattery: out.Ups.GetOnBattery(),
			State:     out.Ups.GetState(),
		}
	}
	out.Alerts = nil
	if out.OnDuty != nil {
		if out.OnDuty.GetPrimary() != nil && out.OnDuty.GetPrimary().GetName() != "" {
			out.OnDuty = &v1.OnDutyNow{
				Primary: &v1.OnDutyPerson{
					Name: out.OnDuty.GetPrimary().GetName(),
				},
			}
		} else {
			out.OnDuty = nil
		}
	}
	return out
}
