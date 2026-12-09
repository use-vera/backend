package assistant

import (
	"context"
	"encoding/json"
	"errors"
)

// Model is the one door to a language model. The assistant speaks this
// small provider-neutral shape; each provider maps it to its own API, so
// moving from a local model to Claude is a change of config, not of code.
type Model interface {
	Chat(ctx context.Context, req ChatRequest) (ChatReply, error)
}

// Role of a turn in the conversation the model sees.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	// RoleTool carries one tool's result back to the model.
	RoleTool Role = "tool"
)

// ToolCall is the model asking to run one tool.
type ToolCall struct {
	ID        string
	Name      string
	Arguments json.RawMessage
}

// Turn is one message in the conversation.
type Turn struct {
	Role    Role
	Content string
	// ToolCalls are what an assistant turn asked to run.
	ToolCalls []ToolCall
	// ToolCallID and ToolName say which call a tool turn answers.
	ToolCallID string
	ToolName   string
	// native is the provider's own form of an assistant turn it produced,
	// sent back as it came (Claude needs its thinking blocks returned
	// unchanged while a reply is being worked out). Only the provider that
	// made it reads it.
	native any
}

// Tool is a function the model may call, described by a JSON schema.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
}

type ChatRequest struct {
	// System is the fixed instructions; Context is what's true for this
	// person right now. Kept apart so a provider can cache the first.
	System  string
	Context string
	Turns   []Turn
	Tools   []Tool
}

type ChatReply struct {
	// Turn is the model's reply, to be appended to the conversation as is.
	Turn Turn
	// Refused is true when the model declined to answer.
	Refused bool
}

// ErrUnavailable means the model couldn't be reached or gave nothing usable.
var ErrUnavailable = errors.New("assistant: the model is unavailable")
