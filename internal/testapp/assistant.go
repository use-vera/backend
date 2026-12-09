package testapp

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/use-vera/backend/internal/assistant"
)

// FakeModel stands in for the assistant's model. A test scripts each call:
// a step sees the request (so it can read earlier tool results) and returns
// the model's next turn. Calls beyond the script fail, as an unreachable
// model would.
type FakeModel struct {
	mu    sync.Mutex
	steps []func(assistant.ChatRequest) assistant.ChatReply
	// Requests are what the assistant sent, in order.
	Requests []assistant.ChatRequest
}

func (f *FakeModel) Chat(_ context.Context, req assistant.ChatRequest) (assistant.ChatReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests = append(f.Requests, req)
	if len(f.steps) == 0 {
		return assistant.ChatReply{}, assistant.ErrUnavailable
	}
	step := f.steps[0]
	f.steps = f.steps[1:]
	return step(req), nil
}

// Script replaces what the model will say next.
func (f *FakeModel) Script(steps ...func(assistant.ChatRequest) assistant.ChatReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = steps
	f.Requests = nil
}

// Says is a step that replies with text.
func Says(text string) func(assistant.ChatRequest) assistant.ChatReply {
	return func(assistant.ChatRequest) assistant.ChatReply {
		return assistant.ChatReply{Turn: assistant.Turn{Role: assistant.RoleAssistant, Content: text}}
	}
}

// Calls is a step that calls one tool with the given arguments.
func Calls(t *testing.T, tool string, args any) func(assistant.ChatRequest) assistant.ChatReply {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return func(assistant.ChatRequest) assistant.ChatReply {
		return assistant.ChatReply{Turn: assistant.Turn{Role: assistant.RoleAssistant,
			ToolCalls: []assistant.ToolCall{{ID: "call_" + tool, Name: tool, Arguments: raw}}}}
	}
}

// LastToolResult is the latest tool result in a request, as JSON.
func LastToolResult(req assistant.ChatRequest) string {
	for i := len(req.Turns) - 1; i >= 0; i-- {
		if req.Turns[i].Role == assistant.RoleTool {
			return req.Turns[i].Content
		}
	}
	return ""
}

// AssistantDailyLimit is the daily limit the test app's assistant uses.
const AssistantDailyLimit = 3
