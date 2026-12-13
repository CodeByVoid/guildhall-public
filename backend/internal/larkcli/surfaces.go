package larkcli

import (
	"context"
	"encoding/json"
	"strings"

	connect "connectrpc.com/connect/v2"
)

// TaskWriteInput configures CreateTask and UpdateTask (`lark-cli task create|update`).
type TaskWriteInput struct {
	TasklistID     string
	TaskID         string
	Summary        string
	Description    string
	Completed      *bool
	DueAt          string
	Extra          map[string]any
	Mode           IdentityMode
	MemberID       string
	IdempotencyKey string
}

// DocWriteInput configures CreateDoc and UpdateDoc (`lark-cli doc create|update`).
type DocWriteInput struct {
	FolderToken    string
	DocID          string
	Title          string
	Content        string
	Patch          map[string]any
	Mode           IdentityMode
	MemberID       string
	IdempotencyKey string
}

// BoardMoveInput configures MoveBoardCard (`lark-cli board card move`).
type BoardMoveInput struct {
	AppToken       string
	TableID        string
	RecordID       string
	Column         string
	SortKey        string
	Mode           IdentityMode
	MemberID       string
	IdempotencyKey string
}

// CreateTask invokes `lark-cli task create`.
func (c *Client) CreateTask(ctx context.Context, in TaskWriteInput) (CLIResponse, error) {
	if strings.TrimSpace(in.Summary) == "" {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdTaskCreate,
			"summary is required", nil)
	}
	payload := map[string]any{
		"summary":     in.Summary,
		"description": in.Description,
	}
	if in.Completed != nil {
		payload["completed"] = *in.Completed
	}
	if in.DueAt != "" {
		payload["due_at"] = in.DueAt
	}
	for k, v := range in.Extra {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdTaskCreate, "marshal task payload", err)
	}
	args := []string{"task", "create"}
	if in.TasklistID != "" {
		args = append(args, "--tasklist-id", in.TasklistID)
	}
	args = append(args, "--payload", string(raw))
	return c.Invoke(ctx, Invocation{
		Args:           args,
		Mode:           in.Mode,
		MemberID:       in.MemberID,
		IdempotencyKey: in.IdempotencyKey,
	})
}

// UpdateTask invokes `lark-cli task update`.
func (c *Client) UpdateTask(ctx context.Context, in TaskWriteInput) (CLIResponse, error) {
	if strings.TrimSpace(in.TaskID) == "" {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdTaskUpdate,
			"task_id is required", nil)
	}
	payload := map[string]any{}
	if in.Summary != "" {
		payload["summary"] = in.Summary
	}
	if in.Description != "" {
		payload["description"] = in.Description
	}
	if in.Completed != nil {
		payload["completed"] = *in.Completed
	}
	if in.DueAt != "" {
		payload["due_at"] = in.DueAt
	}
	for k, v := range in.Extra {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdTaskUpdate, "marshal task payload", err)
	}
	return c.Invoke(ctx, Invocation{
		Args:           []string{"task", "update", "--task-id", in.TaskID, "--payload", string(raw)},
		Mode:           in.Mode,
		MemberID:       in.MemberID,
		IdempotencyKey: in.IdempotencyKey,
	})
}

// CreateDoc invokes `lark-cli doc create` for stage doc exports and weekly reports.
func (c *Client) CreateDoc(ctx context.Context, in DocWriteInput) (CLIResponse, error) {
	if strings.TrimSpace(in.Title) == "" {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdDocCreate,
			"title is required", nil)
	}
	raw, err := json.Marshal(map[string]any{
		"title":   in.Title,
		"content": in.Content,
	})
	if err != nil {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdDocCreate, "marshal doc payload", err)
	}
	args := []string{"doc", "create"}
	if in.FolderToken != "" {
		args = append(args, "--folder-token", in.FolderToken)
	}
	args = append(args, "--payload", string(raw))
	return c.Invoke(ctx, Invocation{
		Args:           args,
		Mode:           in.Mode,
		MemberID:       in.MemberID,
		IdempotencyKey: in.IdempotencyKey,
	})
}

// UpdateDoc invokes `lark-cli doc update`.
func (c *Client) UpdateDoc(ctx context.Context, in DocWriteInput) (CLIResponse, error) {
	if strings.TrimSpace(in.DocID) == "" {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdDocUpdate,
			"doc_id is required", nil)
	}
	payload := map[string]any{}
	if in.Title != "" {
		payload["title"] = in.Title
	}
	if in.Content != "" {
		payload["content"] = in.Content
	}
	if in.Patch != nil {
		payload["patch"] = in.Patch
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdDocUpdate, "marshal doc payload", err)
	}
	return c.Invoke(ctx, Invocation{
		Args:           []string{"doc", "update", "--doc-id", in.DocID, "--payload", string(raw)},
		Mode:           in.Mode,
		MemberID:       in.MemberID,
		IdempotencyKey: in.IdempotencyKey,
	})
}

// GetApproval invokes `lark-cli approval get` to check a Feishu approval instance status.
func (c *Client) GetApproval(ctx context.Context, instanceCode string, mode IdentityMode, memberID string) (CLIResponse, error) {
	if strings.TrimSpace(instanceCode) == "" {
		return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdApprovalGet,
			"instance_code is required", nil)
	}
	if mode == "" {
		mode = IdentityBot
	}
	return c.Invoke(ctx, Invocation{
		Args:     []string{"approval", "get", "--instance-code", instanceCode},
		Mode:     mode,
		MemberID: memberID,
	})
}

// MoveBoardCard invokes `lark-cli board card move`.
func (c *Client) MoveBoardCard(ctx context.Context, in BoardMoveInput) (BaseRecord, error) {
	if strings.TrimSpace(in.AppToken) == "" || strings.TrimSpace(in.TableID) == "" || strings.TrimSpace(in.RecordID) == "" {
		return BaseRecord{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdBoardCardMove,
			"app_token, table_id, and record_id are required", nil)
	}
	args := []string{
		"board", "card", "move",
		"--app-token", in.AppToken,
		"--table-id", in.TableID,
		"--record-id", in.RecordID,
	}
	if in.Column != "" {
		args = append(args, "--column", in.Column)
	}
	if in.SortKey != "" {
		args = append(args, "--sort-key", in.SortKey)
	}
	resp, err := c.Invoke(ctx, Invocation{
		Args:           args,
		Mode:           in.Mode,
		MemberID:       in.MemberID,
		IdempotencyKey: in.IdempotencyKey,
	})
	if err != nil {
		return BaseRecord{}, err
	}
	return decodeBaseRecordData(CmdBoardCardMove, resp.Data)
}
