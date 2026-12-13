package audit

import (
	"context"

	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

// ProfileSink adapts Log to profile.AuditSink (backend/internal/profile/ports.go).
func (l *Log) ProfileSink() profile.AuditSink {
	return profileSink{log: l}
}

type profileSink struct {
	log *Log
}

func (p profileSink) Record(ctx context.Context, ev profile.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := p.log.Append(ctx, Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  "hub",
		Details: ev.Detail,
	})
	return err
}
