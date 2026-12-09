package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Claude is the assistant's model where real people use it.
type Claude struct {
	client anthropic.Client
	model  string
}

// NewClaude talks to the Claude API. baseURL is only set by tests.
func NewClaude(apiKey, model, baseURL string, timeout time.Duration) *Claude {
	options := []option.RequestOption{option.WithAPIKey(apiKey), option.WithRequestTimeout(timeout)}
	if baseURL != "" {
		options = append(options, option.WithBaseURL(baseURL))
	}
	return &Claude{client: anthropic.NewClient(options...), model: model}
}

// Replies are a sentence or two after a few tool calls, but thinking counts
// against this too, so it is generous.
const claudeMaxTokens = 16000

func (c *Claude) Chat(ctx context.Context, req ChatRequest) (ChatReply, error) {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: claudeMaxTokens,
		System: []anthropic.BetaTextBlockParam{
			// The rules never change, so they (and the tools before them) are cached.
			{Text: req.System, CacheControl: anthropic.NewBetaCacheControlEphemeralParam()},
			{Text: req.Context},
		},
		Messages: claudeMessages(req.Turns),
		Tools:    claudeTools(req.Tools),
		// Chat answers are short and mostly come from the tools: low effort
		// keeps them quick.
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortLow},
		// If the model declines for policy reasons, the API retries on a
		// suitable model in the same call.
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
	res, err := c.client.Beta.Messages.New(ctx, params)
	if err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			slog.WarnContext(ctx, "assistant: claude refused the request", "status", apiErr.StatusCode, "request_id", apiErr.RequestID)
		} else {
			slog.WarnContext(ctx, "assistant: claude unreachable", "error", err)
		}
		return ChatReply{}, ErrUnavailable
	}
	if res.StopReason == anthropic.BetaStopReasonRefusal {
		return ChatReply{Refused: true, Turn: Turn{Role: RoleAssistant}}, nil
	}
	turn := Turn{Role: RoleAssistant, native: res.ToParam()}
	var text []string
	for _, block := range res.Content {
		switch b := block.AsAny().(type) {
		case anthropic.BetaTextBlock:
			text = append(text, b.Text)
		case anthropic.BetaToolUseBlock:
			turn.ToolCalls = append(turn.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Arguments: json.RawMessage(b.JSON.Input.Raw())})
		}
	}
	turn.Content = strings.TrimSpace(strings.Join(text, "\n"))
	return ChatReply{Turn: turn}, nil
}

// claudeMessages maps the conversation to Claude's shape: tool results go
// back together in one user message, and the model's own turns are sent
// back exactly as they came.
func claudeMessages(turns []Turn) []anthropic.BetaMessageParam {
	var out []anthropic.BetaMessageParam
	var results []anthropic.BetaContentBlockParamUnion
	flush := func() {
		if len(results) > 0 {
			out = append(out, anthropic.NewBetaUserMessage(results...))
			results = nil
		}
	}
	for _, turn := range turns {
		switch turn.Role {
		case RoleTool:
			results = append(results, anthropic.NewBetaToolResultBlock(turn.ToolCallID, turn.Content, false))
		case RoleAssistant:
			flush()
			if native, ok := turn.native.(anthropic.BetaMessageParam); ok {
				out = append(out, native)
			} else {
				out = append(out, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(turn.Content)}}})
			}
		default:
			flush()
			out = append(out, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(turn.Content)))
		}
	}
	flush()
	return out
}

func claudeTools(tools []Tool) []anthropic.BetaToolUnionParam {
	out := make([]anthropic.BetaToolUnionParam, len(tools))
	for i, tool := range tools {
		schema := anthropic.BetaToolInputSchemaParam{Properties: tool.Parameters["properties"]}
		if required, ok := tool.Parameters["required"].([]string); ok {
			schema.Required = required
		}
		out[i] = anthropic.BetaToolUnionParam{OfTool: &anthropic.BetaToolParam{
			Name: tool.Name, Description: anthropic.String(tool.Description), InputSchema: schema,
		}}
	}
	return out
}
