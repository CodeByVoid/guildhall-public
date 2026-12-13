package hermes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
)

// KanbanItemRequest creates a Hermes Kanban card for a validated Work Order.
// By construction (Dev Plan §0.2 item 5), it carries ZERO sender identity fields.
type KanbanItemRequest struct {
	WorkOrderID     string `json:"work_order_id"`
	ThreadID        string `json:"thread_id"`
	ProjectID       string `json:"project_id,omitempty"`
	Title           string `json:"title"`
	Goal            string `json:"goal"`
	ExecutorProfile string `json:"executor_profile"`
	Worktree        string `json:"worktree,omitempty"`
	Branch          string `json:"branch,omitempty"`
	Priority        string `json:"priority,omitempty"`
	YAML            string `json:"yaml"`
}

// KanbanItem represents one Hermes Kanban board item linked to a Work Order.
type KanbanItem struct {
	Ref             string `json:"kanban_ref"`
	WorkOrderID     string `json:"work_order_id"`
	ThreadID        string `json:"thread_id,omitempty"`
	ProjectID       string `json:"project_id,omitempty"`
	Title           string `json:"title,omitempty"`
	ExecutorProfile string `json:"executor_profile,omitempty"`
	State           string `json:"state"`
	Column          string `json:"column,omitempty"`
	CoderRunID      string `json:"coder_run_id,omitempty"`
	Detail          string `json:"detail,omitempty"`
	CreatedAt       int64  `json:"created_at,omitempty"`
	UpdatedAt       int64  `json:"updated_at,omitempty"`
}

// KanbanDispatchEvent is delivered when Hermes Kanban dispatches a coder run for a Work Order.
type KanbanDispatchEvent struct {
	WorkOrderID string `json:"work_order_id"`
	KanbanRef   string `json:"kanban_ref"`
	CoderRunID  string `json:"coder_run_id,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
}

// KanbanClient abstracts Hermes Kanban item creation and status synchronization so production
// speaks to the Hermes loopback HTTP API (`HTTPKanbanClient`) while standalone/tests can use
// `LocalKanbanClient` or custom fakes.
type KanbanClient interface {
	CreateItem(ctx context.Context, req KanbanItemRequest) (KanbanItem, error)
	GetItem(ctx context.Context, kanbanRef string) (KanbanItem, error)
	UpdateItemState(ctx context.Context, kanbanRef, state, detail string) error
}

// HTTPKanbanClient speaks to the local Hermes API server's Kanban endpoints over loopback HTTP:
//   - POST  /v1/kanban/items
//   - GET   /v1/kanban/items/{ref}
//   - PATCH /v1/kanban/items/{ref}
//
// Zero sender identity is ever placed in request headers or JSON bodies (Dev Plan §0.2 item 5).
type HTTPKanbanClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

var _ KanbanClient = (*HTTPKanbanClient)(nil)

func (c *HTTPKanbanClient) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (c *HTTPKanbanClient) baseURL() (string, error) {
	u := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if u == "" {
		return "", adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Hermes Kanban base URL is not configured", nil)
	}
	return u, nil
}

// CreateItem posts a Work Order to Hermes Kanban (`POST /v1/kanban/items`).
func (c *HTTPKanbanClient) CreateItem(ctx context.Context, req KanbanItemRequest) (KanbanItem, error) {
	base, err := c.baseURL()
	if err != nil {
		return KanbanItem{}, err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return KanbanItem{}, fmt.Errorf("hermes kanban: marshal create request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/kanban/items", bytes.NewReader(raw))
	if err != nil {
		return KanbanItem{}, fmt.Errorf("hermes kanban: build create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if sk := SessionKeyForThread(req.ThreadID); sk != "" {
		httpReq.Header.Set(SessionKeyHeader, sk)
	}

	resp, err := c.client().Do(httpReq)
	if err != nil {
		return KanbanItem{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Hermes Kanban create item failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return KanbanItem{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			fmt.Sprintf("Hermes Kanban POST /v1/kanban/items returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))), nil)
	}
	var item KanbanItem
	if err := json.Unmarshal(body, &item); err != nil {
		return KanbanItem{}, fmt.Errorf("hermes kanban: decode create response: %w", err)
	}
	if strings.TrimSpace(item.Ref) == "" {
		item.Ref = "kb_" + ulid.Make().String()
	}
	if item.WorkOrderID == "" {
		item.WorkOrderID = req.WorkOrderID
	}
	if item.State == "" {
		item.State = WorkOrderStateQueued
	}
	return item, nil
}

// GetItem queries a Hermes Kanban item (`GET /v1/kanban/items/{ref}`).
func (c *HTTPKanbanClient) GetItem(ctx context.Context, kanbanRef string) (KanbanItem, error) {
	base, err := c.baseURL()
	if err != nil {
		return KanbanItem{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/kanban/items/"+url.PathEscape(kanbanRef), nil)
	if err != nil {
		return KanbanItem{}, fmt.Errorf("hermes kanban: build get request: %w", err)
	}
	resp, err := c.client().Do(httpReq)
	if err != nil {
		return KanbanItem{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Hermes Kanban get item failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode == http.StatusNotFound {
		return KanbanItem{}, adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
			fmt.Sprintf("kanban item %q not found", kanbanRef), nil)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return KanbanItem{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			fmt.Sprintf("Hermes Kanban GET returned HTTP %d", resp.StatusCode), nil)
	}
	var item KanbanItem
	if err := json.Unmarshal(body, &item); err != nil {
		return KanbanItem{}, fmt.Errorf("hermes kanban: decode get response: %w", err)
	}
	return item, nil
}

// UpdateItemState synchronizes Work Order state changes back to Hermes Kanban (`PATCH /v1/kanban/items/{ref}`).
func (c *HTTPKanbanClient) UpdateItemState(ctx context.Context, kanbanRef, state, detail string) error {
	base, err := c.baseURL()
	if err != nil {
		return err
	}
	payload := map[string]any{
		"state":  state,
		"column": kanbanColumnForState(state),
	}
	if strings.TrimSpace(detail) != "" {
		payload["detail"] = detail
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("hermes kanban: marshal state update: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, base+"/v1/kanban/items/"+url.PathEscape(kanbanRef), bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("hermes kanban: build state update: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.client().Do(httpReq)
	if err != nil {
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Hermes Kanban update state failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			fmt.Sprintf("Hermes Kanban PATCH returned HTTP %d", resp.StatusCode), nil)
	}
	return nil
}

// LocalKanbanClient is a thread-safe in-process KanbanClient used when Hermes Kanban runs embedded
// or in deterministic unit/acceptance tests.
type LocalKanbanClient struct {
	mu       sync.Mutex
	items    map[string]KanbanItem
	order    []string
	now      func() time.Time
	OnCreate func(item KanbanItem)
}

var _ KanbanClient = (*LocalKanbanClient)(nil)

// NewLocalKanbanClient constructs an in-process LocalKanbanClient.
func NewLocalKanbanClient(now func() time.Time) *LocalKanbanClient {
	if now == nil {
		now = time.Now
	}
	return &LocalKanbanClient{
		items: make(map[string]KanbanItem),
		now:   now,
	}
}

// CreateItem creates and records a Kanban card in memory.
func (k *LocalKanbanClient) CreateItem(_ context.Context, req KanbanItemRequest) (KanbanItem, error) {
	if strings.TrimSpace(req.WorkOrderID) == "" {
		return KanbanItem{}, errors.New("hermes kanban: work_order_id is required")
	}
	nowMs := k.now().UTC().UnixMilli()
	ref := "kb_" + ulid.Make().String()
	item := KanbanItem{
		Ref:             ref,
		WorkOrderID:     req.WorkOrderID,
		ThreadID:        req.ThreadID,
		ProjectID:       req.ProjectID,
		Title:           req.Title,
		ExecutorProfile: req.ExecutorProfile,
		State:           WorkOrderStateQueued,
		Column:          kanbanColumnForState(WorkOrderStateQueued),
		CreatedAt:       nowMs,
		UpdatedAt:       nowMs,
	}
	k.mu.Lock()
	k.items[ref] = item
	k.order = append(k.order, ref)
	cb := k.OnCreate
	k.mu.Unlock()
	if cb != nil {
		cb(item)
	}
	return item, nil
}

// GetItem returns a Kanban card by reference.
func (k *LocalKanbanClient) GetItem(_ context.Context, kanbanRef string) (KanbanItem, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	item, ok := k.items[kanbanRef]
	if !ok {
		return KanbanItem{}, adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
			fmt.Sprintf("kanban item %q not found", kanbanRef), nil)
	}
	return item, nil
}

// UpdateItemState updates the card's state and column.
func (k *LocalKanbanClient) UpdateItemState(_ context.Context, kanbanRef, state, detail string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	item, ok := k.items[kanbanRef]
	if !ok {
		return adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
			fmt.Sprintf("kanban item %q not found", kanbanRef), nil)
	}
	item.State = state
	item.Column = kanbanColumnForState(state)
	item.Detail = detail
	item.UpdatedAt = k.now().UTC().UnixMilli()
	k.items[kanbanRef] = item
	return nil
}

// Items returns all Kanban cards in creation order.
func (k *LocalKanbanClient) Items() []KanbanItem {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]KanbanItem, 0, len(k.order))
	for _, ref := range k.order {
		out = append(out, k.items[ref])
	}
	return out
}

func kanbanColumnForState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case WorkOrderStateQueued, WorkOrderStateHeld:
		return "todo"
	case WorkOrderStateInProgress:
		return "in_progress"
	case WorkOrderStateCompleted:
		return "done"
	case WorkOrderStateFailed:
		return "failed"
	case WorkOrderStateCancelled:
		return "cancelled"
	default:
		return "todo"
	}
}
