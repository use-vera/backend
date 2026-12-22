//go:build integration

package assistant_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/assistant"
	"github.com/use-vera/backend/internal/testapp"
)

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// unique keeps this run's events apart from everything else in the test database.
func unique() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "zq" + hex.EncodeToString(b)
}

// newEvent publishes a ticketed event starting in three days.
func newEvent(t *testing.T, a *testapp.App, host testapp.SignedIn, name string) (string, time.Time) {
	t.Helper()
	start := time.Now().Add(72 * time.Hour).Truncate(time.Minute)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": name, "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": iso(start), "endsAt": iso(start.Add(4 * time.Hour)), "publish": true,
		"tiers": []map[string]any{{"name": "Regular", "priceKobo": 500000, "quantity": 10}},
	}).Expect(t, 201, "")
	return created.Data["event"].(map[string]any)["id"].(string), start
}

// firstEventID reads the first event out of the latest search result.
func firstEventID(t *testing.T, req assistant.ChatRequest) string {
	t.Helper()
	var result struct {
		Events []struct {
			EventID string `json:"eventId"`
		} `json:"events"`
	}
	if err := json.Unmarshal([]byte(testapp.LastToolResult(req)), &result); err != nil || len(result.Events) == 0 {
		t.Fatalf("search gave no events: %s", testapp.LastToolResult(req))
	}
	return result.Events[0].EventID
}

func ask(a *testapp.App, who testapp.SignedIn, body map[string]any) testapp.Response {
	return a.Call("POST", "/me/assistant/messages", who.Access, body)
}

func TestAskingVera(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	word := unique()
	eventID, start := newEvent(t, a, host, "Jazz Night "+word)

	settings := a.Call("GET", "/me/assistant", fan.Access, nil).Expect(t, 200, "").Data
	if settings["enabled"] != true || settings["sees"].(map[string]any)["calendar"] != false ||
		settings["usage"].(map[string]any)["remaining"] != float64(testapp.AssistantDailyLimit) {
		t.Fatalf("defaults: %v", settings)
	}

	// She searches, picks the event, and claims to have held tickets, which she can't.
	a.Call("PATCH", "/me/assistant", fan.Access, map[string]any{"sees": map[string]any{"calendar": true}}).Expect(t, 200, "")
	a.Model.Script(
		testapp.Calls(t, "search_events", map[string]any{"when": "week", "query": word}),
		func(req assistant.ChatRequest) assistant.ChatReply {
			id := firstEventID(t, req)
			if id != eventID {
				t.Errorf("searched %s, want %s", id, eventID)
			}
			if !strings.Contains(testapp.LastToolResult(req), `"clashesWithCalendar":true`) {
				t.Errorf("the busy evening should show as a clash: %s", testapp.LastToolResult(req))
			}
			return testapp.Calls(t, "show_picks", map[string]any{"picks": []map[string]any{{"eventId": id, "why": "Live jazz, your kind of night"}}})(req)
		},
		testapp.Says(`"Jazz Night `+word+`" is on in three days. I've held two tickets for you.`),
		// Sent back once for the claim, she makes it again; the claim is cut.
		testapp.Says(`"Jazz Night `+word+`" is on in three days. I've held two tickets for you.`),
	)
	answered := ask(a, fan, map[string]any{
		"text": "Anything good this week?", "tz": "Africa/Lagos",
		"busy": []map[string]any{{"start": iso(start.Add(-time.Hour)), "end": iso(start.Add(time.Hour))}},
	}).Expect(t, 201, "")
	if answered.Queries > 8 {
		t.Fatalf("asking took %d queries", answered.Queries)
	}
	reply := answered.Data["message"].(map[string]any)
	if strings.Contains(reply["content"].(string), "held") || !strings.Contains(reply["content"].(string), "Jazz Night") {
		t.Fatalf("reply: %q", reply["content"])
	}
	picks := reply["picks"].([]any)
	if len(picks) != 1 || picks[0].(map[string]any)["eventId"] != eventID || picks[0].(map[string]any)["why"] != "Live jazz, your kind of night" ||
		picks[0].(map[string]any)["clashesWithCalendar"] != true {
		t.Fatalf("picks: %v", picks)
	}
	if inputs := reply["inputs"].([]any); len(inputs) != 1 || inputs[0] != "Your calendar" {
		t.Fatalf("inputs: %v", inputs)
	}
	if answered.Data["userMessage"].(map[string]any)["content"] != "Anything good this week?" || answered.Data["usage"].(map[string]any)["used"] != float64(1) {
		t.Fatalf("answer: %v", answered.Data)
	}
	if !strings.Contains(a.Model.Requests[0].Context, "Now:") || !strings.Contains(a.Model.Requests[0].Context, "busy") {
		t.Fatalf("context: %s", a.Model.Requests[0].Context)
	}

	// The conversation, newest first, and the history goes to the model next time.
	listed := a.Call("GET", "/me/assistant/messages", fan.Access, nil).Expect(t, 200, "")
	items := listed.Data["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["role"] != "assistant" || listed.Queries > 3 {
		t.Fatalf("messages: %v (%d queries)", items, listed.Queries)
	}
	a.Model.Script(testapp.Says("Anytime."))
	ask(a, fan, map[string]any{"text": "Thanks"}).Expect(t, 201, "")
	if turns := a.Model.Requests[0].Turns; len(turns) != 3 || turns[0].Content != "Anything good this week?" {
		t.Fatalf("history sent: %+v", turns)
	}

	a.Call("DELETE", "/me/assistant/messages", fan.Access, nil).Expect(t, 200, "")
	if items := a.Call("GET", "/me/assistant/messages", fan.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 0 {
		t.Fatalf("cleared, but: %v", items)
	}
}

func TestVeraOnlyNamesRealEvents(t *testing.T) {
	a := testapp.New(t)
	fan := a.SignUp("Fan")

	// She names an event she never found, is sent back once, and does it again.
	a.Model.Script(testapp.Says(`Try "Imaginary Rave" tonight.`), testapp.Says(`"Imaginary Rave" is the one.`))
	reply := ask(a, fan, map[string]any{"text": "Where should I go?"}).Expect(t, 201, "").Data["message"].(map[string]any)
	if strings.Contains(reply["content"].(string), "Imaginary") || len(reply["picks"].([]any)) != 0 {
		t.Fatalf("an invented event got through: %v", reply)
	}
	if len(a.Model.Requests) != 2 || !strings.Contains(a.Model.Requests[1].Turns[len(a.Model.Requests[1].Turns)-1].Content, "imaginary rave") {
		t.Fatalf("she should have been told once: %d requests", len(a.Model.Requests))
	}

	// show_picks with an id she never found shows nothing.
	a.Model.Script(
		testapp.Calls(t, "show_picks", map[string]any{"picks": []map[string]any{{"eventId": "6f1c2d3e-0000-4000-8000-000000000000", "why": "Trust me"}}}),
		testapp.Says("Here you go."),
	)
	reply = ask(a, fan, map[string]any{"text": "Pick one"}).Expect(t, 201, "").Data["message"].(map[string]any)
	if len(reply["picks"].([]any)) != 0 {
		t.Fatalf("a made-up id became a card: %v", reply["picks"])
	}
}

func TestVerasLimits(t *testing.T) {
	a := testapp.New(t)
	fan := a.SignUp("Fan")
	used := func() float64 {
		return a.Call("GET", "/me/assistant", fan.Access, nil).Expect(t, 200, "").Data["usage"].(map[string]any)["used"].(float64)
	}

	// Turned off, she doesn't answer, and it costs nothing.
	a.Call("PATCH", "/me/assistant", fan.Access, map[string]any{"enabled": false}).Expect(t, 200, "")
	ask(a, fan, map[string]any{"text": "Hello"}).Expect(t, 403, "ASSISTANT_OFF")
	a.Call("PATCH", "/me/assistant", fan.Access, map[string]any{"enabled": true}).Expect(t, 200, "")

	// A model that can't answer doesn't use up a message.
	a.Model.Script()
	ask(a, fan, map[string]any{"text": "Hello"}).Expect(t, 503, "ASSISTANT_UNAVAILABLE")
	if used() != 0 {
		t.Fatal("a failed reply cost a message")
	}

	for range testapp.AssistantDailyLimit {
		a.Model.Script(testapp.Says("Hi!"))
		ask(a, fan, map[string]any{"text": "Hello"}).Expect(t, 201, "")
	}
	a.Model.Script(testapp.Says("Hi!"))
	ask(a, fan, map[string]any{"text": "Hello"}).Expect(t, 429, "ASSISTANT_DAILY_LIMIT")

	// Someone else, so the per-minute limit above doesn't get in the way.
	other := a.SignUp("Other")
	ask(a, other, map[string]any{"text": "   "}).Expect(t, 400, "VALIDATION_FAILED")
	ask(a, other, map[string]any{"text": "Hi", "tz": "Mars/Base"}).Expect(t, 400, "VALIDATION_FAILED")
	ask(a, other, map[string]any{"text": "Hi", "mood": "great"}).Expect(t, 400, "UNKNOWN_FIELD")
	a.Call("GET", "/me/assistant", "", nil).Expect(t, 401, "UNAUTHORIZED")
}

func TestVeraWithoutALimit(t *testing.T) {
	a := testapp.New(t)
	fan := a.SignUp("Fan")
	usage := func(res map[string]any) map[string]any { return res["usage"].(map[string]any) }
	if usage(a.Call("GET", "/me/assistant", fan.Access, nil).Expect(t, 200, "").Data)["unlimited"] != false {
		t.Fatal("someone new has no daily limit")
	}
	// Nobody can give it to themselves.
	a.Call("PATCH", "/me/assistant", fan.Access, map[string]any{"unlimited": true}).Expect(t, 400, "UNKNOWN_FIELD")

	if _, err := a.Pool.Exec(context.Background(), `INSERT INTO assistant_settings (user_id, unlimited) VALUES ($1, true)
		ON CONFLICT (user_id) DO UPDATE SET unlimited = true`, fan.UserID); err != nil {
		t.Fatal(err)
	}
	for range testapp.AssistantDailyLimit + 2 {
		a.Model.Script(testapp.Says("Hi!"))
		if usage(ask(a, fan, map[string]any{"text": "Hello"}).Expect(t, 201, "").Data)["unlimited"] != true {
			t.Fatal("the reply doesn't say they're unlimited")
		}
	}
	// Changing a switch leaves it alone, and off is still off.
	if usage(a.Call("PATCH", "/me/assistant", fan.Access, map[string]any{"enabled": false}).Expect(t, 200, "").Data)["unlimited"] != true {
		t.Fatal("changing settings took it away")
	}
	ask(a, fan, map[string]any{"text": "Hello"}).Expect(t, 403, "ASSISTANT_OFF")
}

func TestVerasBudget(t *testing.T) {
	a := testapp.New(t)
	fan := a.SignUp("Fan")

	a.Call("PATCH", "/me/assistant", fan.Access, map[string]any{"weeklyBudgetKobo": 150}).Expect(t, 400, "VALIDATION_FAILED")
	set := a.Call("PATCH", "/me/assistant", fan.Access, map[string]any{"sees": map[string]any{"budget": true}, "weeklyBudgetKobo": 2000000}).Expect(t, 200, "").Data
	if set["weeklyBudgetKobo"] != float64(2000000) || set["sees"].(map[string]any)["budget"] != true || set["sees"].(map[string]any)["location"] != true {
		t.Fatalf("settings: %v", set)
	}
	a.Model.Script(testapp.Says("Plenty to do."))
	reply := ask(a, fan, map[string]any{"text": "What can I afford?"}).Expect(t, 201, "").Data["message"].(map[string]any)
	if inputs := reply["inputs"].([]any); len(inputs) != 1 || inputs[0] != "₦20,000 left this week" {
		t.Fatalf("inputs: %v", inputs)
	}
	if cleared := a.Call("PATCH", "/me/assistant", fan.Access, map[string]any{"weeklyBudgetKobo": nil}).Expect(t, 200, "").Data; cleared["weeklyBudgetKobo"] != nil {
		t.Fatalf("budget not cleared: %v", cleared)
	}
}

func TestVeraRespectsBlocks(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	word := unique()
	eventID, _ := newEvent(t, a, host, "Rooftop "+word)
	a.Call("POST", "/people/"+fan.UserID+"/block", host.Access, nil).Expect(t, 200, "")

	a.Model.Script(
		testapp.Calls(t, "search_events", map[string]any{"when": "week", "query": word}),
		testapp.Calls(t, "get_event_details", map[string]any{"eventId": eventID}),
		testapp.Says("Nothing on."),
	)
	ask(a, fan, map[string]any{"text": "Rooftops?"}).Expect(t, 201, "")
	for _, req := range a.Model.Requests[1:] {
		if strings.Contains(testapp.LastToolResult(req), eventID) {
			t.Fatalf("a blocked host's event reached her: %s", testapp.LastToolResult(req))
		}
	}
}

// Far from every event (a simulator, or someone travelling), she still finds
// what's on in their city, says so, and doesn't blame their budget.
func TestVeraLooksFurtherWhenNothingIsNear(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	a.Call("PATCH", "/me", fan.Access, map[string]any{"city": "Lagos"}).Expect(t, 200, "")
	word := unique()
	eventID, _ := newEvent(t, a, host, "Faraway "+word)
	california := map[string]any{"latitude": 37.33, "longitude": -122.03}

	search := testapp.Calls(t, "search_events", map[string]any{"when": "all", "query": word, "maxPriceNaira": 100000})
	a.Model.Script(search, testapp.Says("Here you go."))
	reply := ask(a, fan, map[string]any{"text": "What's on this week?", "location": california}).Expect(t, 201, "").Data["message"].(map[string]any)
	result := testapp.LastToolResult(a.Model.Requests[1])
	if !strings.Contains(result, eventID) || !strings.Contains(result, "in Lagos, their city") {
		t.Fatalf("result: %s", result)
	}
	if inputs := reply["inputs"].([]any); len(inputs) != 1 || inputs[0] != "In Lagos" {
		t.Fatalf("inputs: %v", inputs)
	}

	// A price nothing meets shows what there is, and says why.
	a.Model.Script(testapp.Calls(t, "search_events", map[string]any{"when": "week", "query": word, "maxPriceNaira": 1}), testapp.Says("Here you go."))
	ask(a, fan, map[string]any{"text": "Under 1 naira?"}).Expect(t, 201, "")
	if result := testapp.LastToolResult(a.Model.Requests[1]); !strings.Contains(result, "Nothing costs") && !strings.Contains(result, `"free"`) {
		t.Fatalf("result: %s", result)
	}

	// Asked about a day, she can't answer without looking.
	a.Model.Script(testapp.Says("Nothing on."), testapp.Calls(t, "search_events", map[string]any{"when": "week"}), testapp.Says("Here you go."))
	ask(a, fan, map[string]any{"text": "How about this week?"}).Expect(t, 201, "")
	if len(a.Model.Requests) != 3 {
		t.Fatalf("she answered without looking: %d requests", len(a.Model.Requests))
	}
}
