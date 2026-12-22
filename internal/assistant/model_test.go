package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI answers each request with the next canned body and keeps what it was sent.
type fakeAPI struct {
	mu      sync.Mutex
	replies []string
	status  int
	bodies  []map[string]any
	headers []http.Header
}

func (f *fakeAPI) serve(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body isn't JSON: %s", raw)
		}
		f.bodies = append(f.bodies, body)
		f.headers = append(f.headers, r.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`))
			return
		}
		reply := f.replies[0]
		f.replies = f.replies[1:]
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestClaudeSendsToolsAndKeepsItsOwnTurns(t *testing.T) {
	api := &fakeAPI{replies: []string{
		`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"tool_use",
		  "content":[{"type":"thinking","thinking":"","signature":"sig-1"},
		             {"type":"tool_use","id":"toolu_1","name":"search_events","input":{"when":"week"}}],
		  "usage":{"input_tokens":1,"output_tokens":1}}`,
		`{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"end_turn",
		  "content":[{"type":"text","text":"Try \"Jazz Night\"."}],"usage":{"input_tokens":1,"output_tokens":1}}`,
		`{"id":"msg_3","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"refusal",
		  "content":[],"usage":{"input_tokens":1,"output_tokens":1}}`,
	}}
	server := api.serve(t)
	claude := NewClaude("sk-ant-test", "claude-opus-5-5", server.URL, 5*time.Second)
	ctx := context.Background()

	req := ChatRequest{System: "rules", Context: "now", Tools: tools, Turns: []Turn{{Role: RoleUser, Content: "Anything on?"}}}
	first, err := claude.Chat(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Turn.ToolCalls) != 1 || first.Turn.ToolCalls[0].ID != "toolu_1" || string(first.Turn.ToolCalls[0].Arguments) != `{"when":"week"}` {
		t.Fatalf("tool calls: %+v", first.Turn.ToolCalls)
	}

	sent := api.bodies[0]
	if sent["fallbacks"] != "default" || sent["output_config"].(map[string]any)["effort"] != "low" || sent["model"] != "claude-opus-5-5" {
		t.Fatalf("request: %v", sent)
	}
	system := sent["system"].([]any)
	if len(system) != 2 || system[0].(map[string]any)["cache_control"] == nil || system[1].(map[string]any)["text"] != "now" {
		t.Fatalf("system: %v", system)
	}
	search := sent["tools"].([]any)[0].(map[string]any)
	if search["name"] != "search_events" || search["input_schema"].(map[string]any)["required"].([]any)[0] != "when" {
		t.Fatalf("tool: %v", search)
	}
	if beta := api.headers[0].Get("Anthropic-Beta"); !strings.Contains(beta, "server-side-fallback-2026-07-01") {
		t.Fatalf("beta header: %q", beta)
	}
	if api.headers[0].Get("X-Api-Key") != "sk-ant-test" && api.headers[0].Get("Authorization") != "Bearer sk-ant-test" {
		t.Fatalf("the key wasn't sent: %v", api.headers[0])
	}

	// Her turn goes back exactly as it came, thinking included, and the
	// tool's result follows in a user message.
	req.Turns = append(req.Turns, first.Turn, Turn{Role: RoleTool, ToolCallID: "toolu_1", ToolName: "search_events", Content: `{"events":[]}`})
	second, err := claude.Chat(ctx, req)
	if err != nil || second.Turn.Content != `Try "Jazz Night".` {
		t.Fatalf("second reply: %+v %v", second, err)
	}
	messages := api.bodies[1]["messages"].([]any)
	if len(messages) != 3 {
		t.Fatalf("messages: %v", messages)
	}
	mine := messages[1].(map[string]any)
	blocks := mine["content"].([]any)
	if mine["role"] != "assistant" || blocks[0].(map[string]any)["signature"] != "sig-1" || blocks[1].(map[string]any)["id"] != "toolu_1" {
		t.Fatalf("her turn changed on the way back: %v", mine)
	}
	result := messages[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if result["type"] != "tool_result" || result["tool_use_id"] != "toolu_1" {
		t.Fatalf("tool result: %v", result)
	}

	third, err := claude.Chat(ctx, ChatRequest{System: "rules", Turns: []Turn{{Role: RoleUser, Content: "x"}}})
	if err != nil || !third.Refused {
		t.Fatalf("a refusal should say so: %+v %v", third, err)
	}

	api.status = http.StatusBadRequest
	if _, err := claude.Chat(ctx, req); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("an API error should be unavailable, got %v", err)
	}
}

func TestOllamaReadsToolCalls(t *testing.T) {
	api := &fakeAPI{replies: []string{
		// Some models send arguments as a JSON string.
		`{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"search_events","arguments":"{\"when\":\"tonight\"}"}}]}}`,
		`{"message":{"role":"assistant","content":"  Go dancing.  "}}`,
	}}
	server := api.serve(t)
	ollama := NewOllama(server.URL, "qwen2.5:3b", 5*time.Second)
	ctx := context.Background()

	first, err := ollama.Chat(ctx, ChatRequest{System: "rules", Context: "now", Tools: tools, Turns: []Turn{{Role: RoleUser, Content: "Hi"}}})
	if err != nil || len(first.Turn.ToolCalls) != 1 || string(first.Turn.ToolCalls[0].Arguments) != `{"when":"tonight"}` {
		t.Fatalf("tool calls: %+v %v", first.Turn.ToolCalls, err)
	}
	second, err := ollama.Chat(ctx, ChatRequest{System: "rules", Turns: []Turn{{Role: RoleUser, Content: "Hi"}, first.Turn,
		{Role: RoleTool, ToolName: "search_events", Content: "{}"}}})
	if err != nil || second.Turn.Content != "Go dancing." {
		t.Fatalf("reply: %+v %v", second, err)
	}
	messages := api.bodies[1]["messages"].([]any)
	if messages[0].(map[string]any)["role"] != "system" || messages[3].(map[string]any)["tool_name"] != "search_events" {
		t.Fatalf("messages: %v", messages)
	}
}

func TestRepliesAreCleaned(t *testing.T) {
	for in, want := range map[string]string{
		"**Jazz Night** (Showed: x) is on. See [the page](https://vera.app/e/1).": "Jazz Night is on. See the page.",
		"- One\n- Two": "One\nTwo",
		"Go to 6f1c2d3e-0000-4000-8000-000000000000 now": "Go to now",
	} {
		if got := cleanReply(in); got != want {
			t.Errorf("cleanReply(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"Pay 0803 123 4567 or 0123456789 at tickets-cheap.ng/pay. Doors at 8.": "Pay or at. Doors at 8.",
		"Tickets from ₦20,000 on Fri 12 Dec.":                                  "Tickets from ₦20,000 on Fri 12 Dec.",
	} {
		if got := cleanReply(in); got != want {
			t.Errorf("cleanReply(%q) = %q, want %q", in, got, want)
		}
	}
	if got := withoutClaims("It's on Friday. I've held two tickets for you. Doors at 8."); got != "It's on Friday. Doors at 8." {
		t.Errorf("withoutClaims: %q", got)
	}
	if claimsDone("You can buy tickets on its page.") || !claimsDone("Your tickets are reserved.") {
		t.Error("claimsDone is wrong")
	}
	if !sameEvent("prayer night", "community prayer night 22") || sameEvent("rave", "community prayer night") {
		t.Error("sameEvent is wrong")
	}
}

func TestWhatWasAsked(t *testing.T) {
	for question, want := range map[string]string{
		"I need an event for this week": "week", "Okay how about this weekend?": "weekend", "How about NEXT week": "next_week",
		"How about next month": "next_month", "anything tonight": "tonight", "Something next weekend?": "",
		"not this weekend, next week": "", "Can you find something cheaper?": "",
	} {
		if got := whenAsked(question); got != want {
			t.Errorf("%q: got %q, want %q", question, got, want)
		}
	}
	if got := withoutList("Here are some events for this week:\nJazz Night - great\nComedy - fun\n\nEnjoy!"); got != "Here are some events for this week." {
		t.Errorf("list kept: %q", got)
	}
	if got := withoutList("Jazz Night is on Friday.\nIt's ₦5,000."); got != "Jazz Night is on Friday.\nIt's ₦5,000." {
		t.Errorf("a short reply was cut: %q", got)
	}
}

func TestWindows(t *testing.T) {
	// Wednesday 10 December 2026, 9pm in Lagos.
	now := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
	cases := map[string][2]string{
		"tonight":    {"2026-12-10 21:00", "2026-12-11 06:00"},
		"tomorrow":   {"2026-12-11 00:00", "2026-12-12 06:00"},
		"weekend":    {"2026-12-11 00:00", "2026-12-14 06:00"},
		"next_week":  {"2026-12-14 00:00", "2026-12-21 00:00"},
		"next_month": {"2027-01-01 00:00", "2027-02-01 00:00"},
	}
	for when, want := range cases {
		w := windowFor(when, now, lagos)
		got := [2]string{w.from.In(lagos).Format("2006-01-02 15:04"), w.to.In(lagos).Format("2006-01-02 15:04")}
		if got != want {
			t.Errorf("%s: got %v, want %v", when, got, want)
		}
	}
	if w := windowFor("now", now, lagos); !w.live {
		t.Error("now should be live")
	}
	if w := windowFor("whenever", now, lagos); w.to.Sub(w.from) != yearAhead {
		t.Error("anything else should look a year ahead")
	}
}

func TestWeatherOutlook(t *testing.T) {
	now := time.Date(2026, 12, 10, 17, 30, 0, 0, time.UTC)
	hours := []string{}
	chances := []float64{}
	for h := range 24 {
		hours = append(hours, now.Truncate(time.Hour).Add(time.Duration(h)*time.Hour).Format("2006-01-02T15:04"))
		chance := 10.0
		if h == 3 {
			chance = 70
		}
		chances = append(chances, chance)
	}
	body, _ := json.Marshal(map[string]any{"hourly": map[string]any{"time": hours, "precipitation_probability": chances}})
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write(body)
	}))
	defer server.Close()
	weather := NewWeather(server.URL)
	ctx := context.Background()
	// 17:00 UTC + 3 hours = 20:00 UTC = 9pm in Lagos.
	if got := weather.Outlook(ctx, 6.45, 3.39, now, lagos); got != "Rain likely from 9pm" {
		t.Fatalf("outlook: %q", got)
	}
	weather.Outlook(ctx, 6.451, 3.391, now, lagos)
	if calls != 1 {
		t.Fatalf("nearby asks should come from the cache, made %d calls", calls)
	}
	if (*Weather)(nil).Outlook(ctx, 0, 0, now, lagos) != "" || NewWeather("") != nil {
		t.Fatal("no weather should mean no outlook")
	}
}
