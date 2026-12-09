package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Ollama runs a model on the developer's own machine. Development only:
// config refuses it where real people are.
type Ollama struct {
	baseURL string
	model   string
	client  *http.Client
}

func NewOllama(baseURL, model string, timeout time.Duration) *Ollama {
	return &Ollama{baseURL: strings.TrimRight(baseURL, "/"), model: model, client: &http.Client{Timeout: timeout}}
}

type ollamaFunction struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type ollamaToolCall struct {
	Function ollamaFunction `json:"function"`
}

type ollamaMessage struct {
	Role      string           `json:"role"`
	Content   string           `json:"content"`
	ToolCalls []ollamaToolCall `json:"tool_calls,omitempty"`
	ToolName  string           `json:"tool_name,omitempty"`
}

type ollamaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

func (o *Ollama) Chat(ctx context.Context, req ChatRequest) (ChatReply, error) {
	messages := []ollamaMessage{{Role: "system", Content: req.System + "\n" + req.Context}}
	for _, turn := range req.Turns {
		message := ollamaMessage{Role: string(turn.Role), Content: turn.Content, ToolName: turn.ToolName}
		for _, call := range turn.ToolCalls {
			message.ToolCalls = append(message.ToolCalls, ollamaToolCall{Function: ollamaFunction{Name: call.Name, Arguments: call.Arguments}})
		}
		messages = append(messages, message)
	}
	tools := make([]ollamaTool, len(req.Tools))
	for i, tool := range req.Tools {
		tools[i].Type = "function"
		tools[i].Function.Name, tools[i].Function.Description, tools[i].Function.Parameters = tool.Name, tool.Description, tool.Parameters
	}
	body, err := json.Marshal(map[string]any{
		"model": o.model, "stream": false, "options": map[string]any{"temperature": 0.4},
		"messages": messages, "tools": tools,
	})
	if err != nil {
		return ChatReply{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return ChatReply{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	res, err := o.client.Do(httpReq)
	if err != nil {
		slog.WarnContext(ctx, "assistant: ollama unreachable", "error", err)
		return ChatReply{}, ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		slog.WarnContext(ctx, "assistant: ollama refused", "status", res.StatusCode)
		return ChatReply{}, ErrUnavailable
	}
	var out struct {
		Message ollamaMessage `json:"message"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return ChatReply{}, ErrUnavailable
	}
	turn := Turn{Role: RoleAssistant, Content: strings.TrimSpace(out.Message.Content)}
	for i, call := range out.Message.ToolCalls {
		if call.Function.Name == "" {
			continue
		}
		args := call.Function.Arguments
		// Some models send the arguments as a JSON string rather than an object.
		var asString string
		if json.Unmarshal(args, &asString) == nil {
			args = json.RawMessage(asString)
		}
		turn.ToolCalls = append(turn.ToolCalls, ToolCall{ID: fmt.Sprintf("call_%d", i), Name: call.Function.Name, Arguments: args})
	}
	return ChatReply{Turn: turn}, nil
}
