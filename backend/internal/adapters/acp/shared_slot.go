package acp

import (
	"context"
	"fmt"
	"strings"
	"sync"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// Canonical wait reason and i18n keys for V6-13 lean shared 2nd executor slot (i18n/messages/*.yaml).
const (
	WaitReasonAgentSlot    = "agent_slot"
	WaitKeyAgentSlot       = "turn.wait.agentSlot"
	WaitKeyAgentSlotYouCan = "turn.wait.agentSlot.youCan"
	WaitKeySharedSlot      = "turn.wait.sharedSlot"
)

// FormatAgentSlotWait renders `turn.wait.agentSlot` (`"Waiting for an agent slot · {n} ahead"` in
// `en` and `"等待智能体槽位 · 前面还有 {n} 个"` in `zh-Hans`, matching `i18n/messages/{en,zh-Hans}.yaml`).
func FormatAgentSlotWait(locale string, nAhead int) string {
	if nAhead < 1 {
		nAhead = 1
	}
	if strings.EqualFold(strings.TrimSpace(locale), "zh-Hans") {
		return fmt.Sprintf("等待智能体槽位 · 前面还有 %d 个", nAhead)
	}
	return fmt.Sprintf("Waiting for an agent slot · %d ahead", nAhead)
}

// WaitNotice describes why a Codex or ACP turn is queued behind the lean shared 2nd executor slot.
type WaitNotice struct {
	Reason         string // "agent_slot"
	Key            string // "turn.wait.agentSlot"
	NAhead         int    // 1-based position ahead in arrival order
	Message        string // "Waiting for an agent slot · 1 ahead"
	HoldingBackend string // "codex" | "acp"
	WaitingBackend string // "codex" | "acp"
}

// SharedSlotSnapshot is a point-in-time operational snapshot of SharedExecutorSlotPool.
type SharedSlotSnapshot struct {
	Profile        limits.Name
	AcpAllowed     bool
	ShareSlot      bool
	CodexUsed      int
	ACPUsed        int
	WaitingCount   int
	HoldingBackend string
}

type slotWaiter struct {
	backend string
	granted chan struct{}
	done    bool
}

// SlotLease represents one active reservation in SharedExecutorSlotPool.
// Callers MUST invoke Release when the turn finishes so queued waiters start automatically.
type SlotLease struct {
	pool    *SharedExecutorSlotPool
	backend string
	once    sync.Once
}

// Backend returns the backend kind (`codex` or `acp`) that holds this lease.
func (l *SlotLease) Backend() string {
	if l == nil {
		return ""
	}
	return l.backend
}

// Release returns the executor slot to the pool and immediately wakes the next FIFO waiter.
func (l *SlotLease) Release() {
	if l == nil || l.pool == nil {
		return
	}
	l.once.Do(func() {
		l.pool.release(l.backend)
	})
}

// SharedExecutorSlotPool enforces V6-13 (Master Plan Part 21.5, C5.4, R46) across Codex and ACP:
//   - ACP is ALWAYS allowed on `lean` (`caps.AcpAllowed() == true`, zero lean refusal!).
//   - On `lean` (`caps.CodexACPShareSlot() == true`), Codex and ACP share the second coding executor
//     slot (`codex_live + acp_live <= 1`): when one holds the slot, the other waits in strict FIFO
//     arrival order with `turn.wait.agentSlot` (`"Waiting for an agent slot · {n} ahead"`) and
//     starts automatically the instant the first finishes.
//   - On `standard` / `plus` (`caps.CodexACPShareSlot() == false`), Codex and ACP run concurrently
//     up to their respective profile caps (`Caps.CodexProcesses()`, `Caps.ACPProcesses()`, bounded by
//     `Caps.ExecutorProcessesTotal()`).
type SharedExecutorSlotPool struct {
	caps limits.Caps

	mu        sync.Mutex
	codexUsed int
	acpUsed   int
	waiters   []*slotWaiter
}

// NewSharedExecutorSlotPool creates a slot pool bounded strictly by caps (`limits.Caps`).
func NewSharedExecutorSlotPool(caps limits.Caps) *SharedExecutorSlotPool {
	if caps.Name() == "" {
		caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	return &SharedExecutorSlotPool{caps: caps}
}

// Caps returns the immutable limits.Caps backing this pool.
func (p *SharedExecutorSlotPool) Caps() limits.Caps { return p.caps }

// Snapshot returns the current occupancy and waiter state.
func (p *SharedExecutorSlotPool) Snapshot() SharedSlotSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return SharedSlotSnapshot{
		Profile:        p.caps.Name(),
		AcpAllowed:     p.caps.AcpAllowed(),
		ShareSlot:      p.caps.CodexACPShareSlot(),
		CodexUsed:      p.codexUsed,
		ACPUsed:        p.acpUsed,
		WaitingCount:   len(p.waiters),
		HoldingBackend: p.holdingBackendLocked(),
	}
}

// Acquire reserves a slot for `backend` (`adapters.KindCodex` or `adapters.KindACP`).
// If the slot is currently occupied, onWait (when non-nil) is called synchronously with the exact
// `turn.wait.agentSlot` notice (`"Waiting for an agent slot · {n} ahead"`) before blocking until
// the slot frees or ctx is canceled.
func (p *SharedExecutorSlotPool) Acquire(ctx context.Context, backend string, onWait func(WaitNotice)) (*SlotLease, error) {
	b := strings.ToLower(strings.TrimSpace(backend))
	if b != adapters.KindCodex && b != adapters.KindACP {
		return nil, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("shared executor slot supports only codex or acp, got %q", backend), nil)
	}
	if b == adapters.KindACP && (!p.caps.AcpAllowed() || p.caps.ACPProcesses() <= 0) {
		return nil, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"ACP adapter is disabled by configuration (acp_processes = 0)", nil)
	}
	if b == adapters.KindCodex && p.caps.CodexProcesses() <= 0 {
		return nil, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Codex adapter is disabled by configuration (codex_processes = 0)", nil)
	}

	p.mu.Lock()
	if len(p.waiters) == 0 && p.canAcquireLocked(b) {
		p.reserveLocked(b)
		p.mu.Unlock()
		return &SlotLease{pool: p, backend: b}, nil
	}

	// Enqueue in strict FIFO arrival order; compute 1-based ahead count.
	w := &slotWaiter{
		backend: b,
		granted: make(chan struct{}),
	}
	p.waiters = append(p.waiters, w)
	nAhead := len(p.waiters)
	notice := WaitNotice{
		Reason:         WaitReasonAgentSlot,
		Key:            WaitKeyAgentSlot,
		NAhead:         nAhead,
		Message:        FormatAgentSlotWait("en", nAhead),
		HoldingBackend: p.holdingBackendLocked(),
		WaitingBackend: b,
	}
	p.mu.Unlock()

	if onWait != nil {
		onWait(notice)
	}

	select {
	case <-w.granted:
		return &SlotLease{pool: p, backend: b}, nil
	case <-ctx.Done():
		p.mu.Lock()
		alreadyGranted := w.done
		if !alreadyGranted {
			p.removeWaiterLocked(w)
		}
		p.mu.Unlock()
		if alreadyGranted {
			// A release raced with cancellation and already transferred the slot to us: give it back.
			p.release(b)
		}
		return nil, ctx.Err()
	}
}

func (p *SharedExecutorSlotPool) release(backend string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch backend {
	case adapters.KindCodex:
		if p.codexUsed > 0 {
			p.codexUsed--
		}
	case adapters.KindACP:
		if p.acpUsed > 0 {
			p.acpUsed--
		}
	}
	p.wakeWaitersLocked()
}

func (p *SharedExecutorSlotPool) wakeWaitersLocked() {
	// Strict FIFO arrival-order wakeup: grant the front waiter(s) whose pool has capacity.
	for len(p.waiters) > 0 {
		w := p.waiters[0]
		if !p.canAcquireLocked(w.backend) {
			break
		}
		p.waiters = p.waiters[1:]
		p.reserveLocked(w.backend)
		w.done = true
		close(w.granted)
	}
}

func (p *SharedExecutorSlotPool) removeWaiterLocked(target *slotWaiter) {
	for i, w := range p.waiters {
		if w == target {
			p.waiters = append(p.waiters[:i], p.waiters[i+1:]...)
			break
		}
	}
	// Removing a blocked head waiter might unblock a compatible waiter behind it (e.g. on standard).
	p.wakeWaitersLocked()
}

func (p *SharedExecutorSlotPool) canAcquireLocked(backend string) bool {
	total := p.codexUsed + p.acpUsed
	if total >= p.caps.ExecutorProcessesTotal() {
		return false
	}
	if p.caps.CodexACPShareSlot() && total >= 1 {
		return false
	}
	switch backend {
	case adapters.KindCodex:
		return p.codexUsed < p.caps.CodexProcesses()
	case adapters.KindACP:
		return p.acpUsed < p.caps.ACPProcesses()
	default:
		return false
	}
}

func (p *SharedExecutorSlotPool) reserveLocked(backend string) {
	switch backend {
	case adapters.KindCodex:
		p.codexUsed++
	case adapters.KindACP:
		p.acpUsed++
	}
}

func (p *SharedExecutorSlotPool) holdingBackendLocked() string {
	switch {
	case p.codexUsed > 0 && p.acpUsed > 0:
		return "codex+acp"
	case p.codexUsed > 0:
		return adapters.KindCodex
	case p.acpUsed > 0:
		return adapters.KindACP
	default:
		return ""
	}
}
