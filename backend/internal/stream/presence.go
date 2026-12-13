package stream

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

type presenceEntry struct {
	state     v1.PresenceState
	expiresAt time.Time
}

// presenceHub manages ephemeral in-memory presence (45 s TTL), typing (5 s TTL), and per-device
// ActivityPing rate limiting (60 s) per Dev Plan §2.4, §3.4, and Master Plan C2.
type presenceHub struct {
	hub *Hub

	mu           sync.Mutex
	presence     map[string]map[string]map[string]presenceEntry // threadID -> memberID -> deviceID -> entry
	typing       map[string]map[string]time.Time                // threadID -> memberID -> expiresAt
	lastActivity map[string]time.Time                           // deviceID -> last forwarded ActivityPing
}

func newPresenceHub(hub *Hub) *presenceHub {
	return &presenceHub{
		hub:          hub,
		presence:     make(map[string]map[string]map[string]presenceEntry),
		typing:       make(map[string]map[string]time.Time),
		lastActivity: make(map[string]time.Time),
	}
}

func presenceRank(s v1.PresenceState) int {
	switch s {
	case v1.PresenceState_PRESENCE_STATE_FOCUSED:
		return 3
	case v1.PresenceState_PRESENCE_STATE_OPEN:
		return 2
	case v1.PresenceState_PRESENCE_STATE_BACKGROUND:
		return 1
	default:
		return 0
	}
}

// UpdatePresence records a member device's presence in threadID and broadcasts PresenceUpdate
// when the effective presence map of threadID changes.
func (p *presenceHub) UpdatePresence(threadID, memberID, deviceID string, state v1.PresenceState) {
	if threadID == "" || memberID == "" || deviceID == "" {
		return
	}
	now := p.hub.cfg.Now()
	expiresAt := now.Add(p.hub.cfg.PresenceTTL)

	p.mu.Lock()
	before := p.snapshotThreadLocked(threadID, now)

	if state == v1.PresenceState_PRESENCE_STATE_UNSPECIFIED {
		if members := p.presence[threadID]; members != nil {
			if devs := members[memberID]; devs != nil {
				delete(devs, deviceID)
				if len(devs) == 0 {
					delete(members, memberID)
				}
			}
			if len(members) == 0 {
				delete(p.presence, threadID)
			}
		}
	} else {
		members := p.presence[threadID]
		if members == nil {
			members = make(map[string]map[string]presenceEntry)
			p.presence[threadID] = members
		}
		devs := members[memberID]
		if devs == nil {
			devs = make(map[string]presenceEntry)
			members[memberID] = devs
		}
		devs[deviceID] = presenceEntry{state: state, expiresAt: expiresAt}
	}

	after := p.snapshotThreadLocked(threadID, now)
	changed := !equalPresenceSlices(before, after)
	p.mu.Unlock()

	if changed {
		p.broadcastPresence(threadID, after)
	}
}

// UpdateTyping refreshes memberID's typing indicator in threadID (TTL 5 s) and broadcasts
// TypingUpdate to subscribers of `thread:<threadID>`.
func (p *presenceHub) UpdateTyping(threadID, memberID string, sender *conn) {
	if threadID == "" || memberID == "" {
		return
	}
	now := p.hub.cfg.Now()
	p.mu.Lock()
	members := p.typing[threadID]
	if members == nil {
		members = make(map[string]time.Time)
		p.typing[threadID] = members
	}
	members[memberID] = now.Add(p.hub.cfg.TypingTTL)
	p.mu.Unlock()

	p.hub.publishEphemeral("thread:"+threadID, &v1.ServerFrame{
		Frame: &v1.ServerFrame_TypingUpdate{
			TypingUpdate: &v1.TypingUpdate{
				ThreadId: threadID,
				MemberId: memberID,
			},
		},
	}, sender)
}

// RecordActivity forwards ActivityPing to ActivitySink at most once per ActivityMinInterval (60 s)
// per device (Master Plan C2).
func (p *presenceHub) RecordActivity(ctx context.Context, memberID, deviceID string, focused, hadInputLast5Min bool) {
	if memberID == "" || deviceID == "" || p.hub.cfg.Activity == nil {
		return
	}
	now := p.hub.cfg.Now()
	p.mu.Lock()
	last, ok := p.lastActivity[deviceID]
	if ok && now.Sub(last) < p.hub.cfg.ActivityMinInterval {
		p.mu.Unlock()
		return
	}
	p.lastActivity[deviceID] = now
	p.mu.Unlock()

	if err := p.hub.cfg.Activity.RecordActivity(ctx, memberID, deviceID, focused, hadInputLast5Min); err != nil {
		p.hub.cfg.Logger.Warn("stream: record activity failed", "member_id", memberID, "device_id", deviceID, "err", err)
	}
}

// Disconnect removes all presence and typing entries belonging to deviceID and broadcasts
// PresenceUpdate for every affected thread.
func (p *presenceHub) Disconnect(memberID, deviceID string) {
	if deviceID == "" {
		return
	}
	now := p.hub.cfg.Now()
	type update struct {
		threadID string
		members  []*v1.MemberPresence
	}
	var updates []update

	p.mu.Lock()
	delete(p.lastActivity, deviceID)
	for threadID, members := range p.presence {
		devs := members[memberID]
		if devs == nil {
			continue
		}
		if _, had := devs[deviceID]; !had {
			continue
		}
		before := p.snapshotThreadLocked(threadID, now)
		delete(devs, deviceID)
		if len(devs) == 0 {
			delete(members, memberID)
		}
		if len(members) == 0 {
			delete(p.presence, threadID)
		}
		after := p.snapshotThreadLocked(threadID, now)
		if !equalPresenceSlices(before, after) {
			updates = append(updates, update{threadID: threadID, members: after})
		}
	}
	// Remove typing entries for memberID if they have no other devices present in the thread.
	for threadID, typers := range p.typing {
		if _, ok := typers[memberID]; ok {
			if p.presence[threadID] == nil || len(p.presence[threadID][memberID]) == 0 {
				delete(typers, memberID)
				if len(typers) == 0 {
					delete(p.typing, threadID)
				}
			}
		}
	}
	p.mu.Unlock()

	for _, u := range updates {
		p.broadcastPresence(u.threadID, u.members)
	}
}

// Sweep removes expired presence and typing entries and emits PresenceUpdate for changed threads.
func (p *presenceHub) Sweep() {
	now := p.hub.cfg.Now()
	type update struct {
		threadID string
		members  []*v1.MemberPresence
	}
	var updates []update

	p.mu.Lock()
	for threadID, members := range p.presence {
		changed := false
		for memberID, devs := range members {
			for devID, entry := range devs {
				if !entry.expiresAt.After(now) {
					delete(devs, devID)
					changed = true
				}
			}
			if len(devs) == 0 {
				delete(members, memberID)
			}
		}
		if len(members) == 0 {
			delete(p.presence, threadID)
		}
		if changed {
			updates = append(updates, update{
				threadID: threadID,
				members:  p.snapshotThreadLocked(threadID, now),
			})
		}
	}
	for threadID, typers := range p.typing {
		for memberID, exp := range typers {
			if !exp.After(now) {
				delete(typers, memberID)
			}
		}
		if len(typers) == 0 {
			delete(p.typing, threadID)
		}
	}
	p.mu.Unlock()

	for _, u := range updates {
		p.broadcastPresence(u.threadID, u.members)
	}
}

// Snapshot returns the current active presence list for threadID (sorted by member_id).
func (p *presenceHub) Snapshot(threadID string) []*v1.MemberPresence {
	now := p.hub.cfg.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotThreadLocked(threadID, now)
}

func (p *presenceHub) snapshotThreadLocked(threadID string, now time.Time) []*v1.MemberPresence {
	members := p.presence[threadID]
	if len(members) == 0 {
		return nil
	}
	out := make([]*v1.MemberPresence, 0, len(members))
	for memberID, devs := range members {
		best := v1.PresenceState_PRESENCE_STATE_UNSPECIFIED
		for _, entry := range devs {
			if !entry.expiresAt.After(now) {
				continue
			}
			if presenceRank(entry.state) > presenceRank(best) {
				best = entry.state
			}
		}
		if best != v1.PresenceState_PRESENCE_STATE_UNSPECIFIED {
			out = append(out, &v1.MemberPresence{
				MemberId: memberID,
				State:    best,
			})
		}
	}
	slices.SortFunc(out, func(a, b *v1.MemberPresence) int {
		return strings.Compare(a.GetMemberId(), b.GetMemberId())
	})
	return out
}

func equalPresenceSlices(a, b []*v1.MemberPresence) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].GetMemberId() != b[i].GetMemberId() || a[i].GetState() != b[i].GetState() {
			return false
		}
	}
	return true
}

func (p *presenceHub) broadcastPresence(threadID string, members []*v1.MemberPresence) {
	p.hub.publishEphemeral("thread:"+threadID, &v1.ServerFrame{
		Frame: &v1.ServerFrame_PresenceUpdate{
			PresenceUpdate: &v1.PresenceUpdate{
				ThreadId: threadID,
				Members:  members,
			},
		},
	}, nil)
}
