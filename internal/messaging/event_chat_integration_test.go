//go:build integration

package messaging_test

import (
	"context"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

type chatEvent struct{ id, dateID, tierID string }

func hostEvent(t *testing.T, a *testapp.App, host testapp.SignedIn, publish bool) chatEvent {
	t.Helper()
	start := time.Now().Add(10 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Chat Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(4 * time.Hour).UTC().Format(time.RFC3339),
		"tiers": []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 50}}, "publish": publish,
	}).Expect(t, 201, "")
	return chatEvent{
		id:     created.Data["event"].(map[string]any)["id"].(string),
		dateID: created.Data["date"].(map[string]any)["id"].(string),
		tierID: created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string),
	}
}

func attend(t *testing.T, a *testapp.App, e chatEvent, who testapp.SignedIn) string {
	t.Helper()
	bought := a.Call("POST", "/events/"+e.id+"/checkout", who.Access, map[string]any{"dateId": e.dateID, "tierId": e.tierID, "quantity": 1}).Expect(t, 201, "")
	return bought.Data["order"].(map[string]any)["ticketIds"].([]any)[0].(string)
}

func chatSend(t *testing.T, a *testapp.App, who testapp.SignedIn, e chatEvent, body map[string]any) testapp.Response {
	t.Helper()
	return a.Call("POST", "/events/"+e.id+"/chat/messages", who.Access, body)
}

func inboxKinds(t *testing.T, a *testapp.App, who testapp.SignedIn) []string {
	t.Helper()
	var kinds []string
	for _, item := range a.Call("GET", "/me/notifications", who.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
		kinds = append(kinds, item.(map[string]any)["kind"].(string))
	}
	return kinds
}

func TestWhoCanUseAnEventsChat(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	door := a.SignUp("Door")
	outsider := a.SignUp("Outsider")
	e := hostEvent(t, a, host, true)
	ticket := attend(t, a, e, fan)
	a.Call("POST", "/events/"+e.id+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")

	empty := a.Call("GET", "/events/"+e.id+"/chat", fan.Access, nil).Expect(t, 200, "")
	if len(empty.Data["messages"].([]any)) != 0 || empty.Data["conversationId"] != nil || empty.Data["canMentionEveryone"] != false {
		t.Fatalf("empty chat: %v", empty.Data)
	}
	for _, who := range []testapp.SignedIn{fan, door, host} {
		chatSend(t, a, who, e, map[string]any{"body": "hello from " + who.UserID}).Expect(t, 201, "")
	}
	chat := a.Call("GET", "/events/"+e.id+"/chat", fan.Access, nil).Expect(t, 200, "")
	if chat.Queries > 3 || len(chat.Data["messages"].([]any)) != 3 {
		t.Fatalf("chat (%d queries): %v", chat.Queries, chat.Data)
	}

	a.Call("GET", "/events/"+e.id+"/chat", outsider.Access, nil).Expect(t, 404, "EVENT_CHAT_NOT_FOUND")
	chatSend(t, a, outsider, e, map[string]any{"body": "let me in"}).Expect(t, 404, "EVENT_CHAT_NOT_FOUND")
	a.Call("GET", "/events/"+e.id+"/chat/mentions", outsider.Access, nil).Expect(t, 404, "EVENT_CHAT_NOT_FOUND")
	a.Call("GET", "/events/00000000-0000-4000-8000-000000000000/chat", fan.Access, nil).Expect(t, 404, "EVENT_CHAT_NOT_FOUND")
	chatSend(t, a, fan, e, map[string]any{"body": "card", "eventId": e.id}).Expect(t, 400, "UNKNOWN_FIELD")

	// A refunded ticket is a way out of the chat.
	a.Pool.Exec(context.Background(), "UPDATE tickets SET status = 'refunded' WHERE id = $1", ticket)
	chatSend(t, a, fan, e, map[string]any{"body": "still here?"}).Expect(t, 404, "EVENT_CHAT_NOT_FOUND")

	// A draft's chat is the host's alone.
	draft := hostEvent(t, a, host, false)
	a.Call("GET", "/events/"+draft.id+"/chat", host.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/events/"+draft.id+"/chat", door.Access, nil).Expect(t, 404, "EVENT_CHAT_NOT_FOUND")
}

func TestMentionsReachOnlyPeopleInTheChat(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host Person")
	fan := a.SignUp("Fan Person")
	friend := a.SignUp("Friend Person")
	outsider := a.SignUp("Outsider")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	attend(t, a, e, friend)

	sent := chatSend(t, a, fan, e, map[string]any{
		"body": "@Host @Outsider @me see you there", "mentions": []string{host.UserID, outsider.UserID, fan.UserID, host.UserID},
	}).Expect(t, 201, "")
	if sent.Queries > 8 {
		t.Fatalf("sending took %d queries", sent.Queries)
	}
	mentions := sent.Data["message"].(map[string]any)["mentions"].([]any)
	if len(mentions) != 1 || mentions[0].(map[string]any)["id"] != host.UserID {
		t.Fatalf("kept mentions: %v", mentions)
	}
	if kinds := inboxKinds(t, a, host); len(kinds) != 1 || kinds[0] != "event_chat_mention" {
		t.Fatalf("host inbox: %v", kinds)
	}
	for _, who := range []testapp.SignedIn{outsider, fan, friend} {
		if kinds := inboxKinds(t, a, who); len(kinds) != 0 {
			t.Fatalf("%s was told: %v", who.UserID, kinds)
		}
	}

	// The @ picker shows people in the chat only.
	picked := a.Call("GET", "/events/"+e.id+"/chat/mentions?q=pers", fan.Access, nil).Expect(t, 200, "")
	ids := map[any]bool{}
	for _, item := range picked.Data["items"].([]any) {
		ids[item.(map[string]any)["id"]] = true
	}
	if !ids[host.UserID] || !ids[friend.UserID] || ids[fan.UserID] || ids[outsider.UserID] || picked.Data["canMentionEveryone"] != false {
		t.Fatalf("picker: %v", picked.Data)
	}
}

func TestOnlyTheHostMentionsEveryone(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	friend := a.SignUp("Friend")
	door := a.SignUp("Door")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	attend(t, a, e, friend)
	a.Call("POST", "/events/"+e.id+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")

	chatSend(t, a, fan, e, map[string]any{"body": "EVERYONE", "mentionsEveryone": true}).Expect(t, 403, "MENTION_NOT_ALLOWED")
	sent := chatSend(t, a, host, e, map[string]any{"body": "Doors open at 7", "mentionsEveryone": true}).Expect(t, 201, "")
	if sent.Queries > 8 {
		t.Fatalf("mentioning everyone took %d queries", sent.Queries)
	}
	for _, who := range []testapp.SignedIn{fan, friend, door} {
		mentioned := 0
		for _, kind := range inboxKinds(t, a, who) {
			if kind == "event_chat_mention" {
				mentioned++
			}
		}
		if mentioned != 1 {
			t.Fatalf("%s was mentioned %d times", who.UserID, mentioned)
		}
	}
	if len(inboxKinds(t, a, host)) != 0 {
		t.Fatal("the host was told about their own message")
	}
	// A few an hour per host; the fan's refused tries didn't use any up.
	for range 4 {
		chatSend(t, a, host, e, map[string]any{"body": "again", "mentionsEveryone": true}).Expect(t, 201, "")
	}
	chatSend(t, a, host, e, map[string]any{"body": "too much", "mentionsEveryone": true}).Expect(t, 429, "RATE_LIMITED")
}

func TestOnlyTheAuthorChangesAnEventMessage(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)
	message := chatSend(t, a, fan, e, map[string]any{"body": "first", "clientId": "e-1"}).Expect(t, 201, "").Data["message"].(map[string]any)
	chatSend(t, a, fan, e, map[string]any{"body": "first", "clientId": "e-1"}).Expect(t, 200, "")
	path := "/events/" + e.id + "/chat/messages/" + message["id"].(string)

	a.Call("PATCH", path, host.Access, map[string]any{"body": "hacked"}).Expect(t, 404, "MESSAGE_NOT_FOUND")
	a.Call("DELETE", path, host.Access, nil).Expect(t, 404, "MESSAGE_NOT_FOUND")
	if edited := a.Call("PATCH", path, fan.Access, map[string]any{"body": "first, edited"}).Expect(t, 200, "").Data["message"].(map[string]any); edited["body"] != "first, edited" {
		t.Fatalf("edit: %v", edited)
	}
	if unsent := a.Call("DELETE", path, fan.Access, nil).Expect(t, 200, "").Data["message"].(map[string]any); unsent["deleted"] != true {
		t.Fatalf("unsend: %v", unsent)
	}
	reply := chatSend(t, a, fan, e, map[string]any{"body": "reply", "replyToId": message["id"]}).Expect(t, 201, "")
	if reply.Data["message"].(map[string]any)["replyTo"].(map[string]any)["deleted"] != true {
		t.Fatalf("reply to an unsent message: %v", reply.Data)
	}
}

func TestEventChatsListAndLiveMessages(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	outsider := a.SignUp("Outsider")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, fan)

	fanSocket := open(t, a, base, fan)
	fanSocket.send(map[string]any{"type": "subscribe", "topic": "event:" + e.id})
	if got := fanSocket.next(); got["type"] != "subscribed" {
		t.Fatalf("subscribe: %v", got)
	}
	outsiderSocket := open(t, a, base, outsider)
	outsiderSocket.send(map[string]any{"type": "subscribe", "topic": "event:" + e.id})
	if got := outsiderSocket.next(); got["code"] != "UNKNOWN_TOPIC" {
		t.Fatalf("an outsider followed the chat: %v", got)
	}

	chatSend(t, a, host, e, map[string]any{"body": "Welcome!"}).Expect(t, 201, "")
	if got := fanSocket.next(); got["type"] != "chat.message.created" || got["data"].(map[string]any)["body"] != "Welcome!" {
		t.Fatalf("live message: %v", got)
	}

	chats := a.Call("GET", "/me/event-chats", fan.Access, nil).Expect(t, 200, "")
	if chats.Queries > 3 {
		t.Fatalf("event chats took %d queries", chats.Queries)
	}
	found := false
	for _, item := range chats.Data["items"].([]any) {
		chat := item.(map[string]any)
		if chat["event"].(map[string]any)["id"] == e.id {
			found = chat["lastMessage"].(map[string]any)["preview"] == "Welcome!"
		}
	}
	if !found {
		t.Fatalf("the fan's event chats: %v", chats.Data)
	}
	if items := a.Call("GET", "/me/event-chats", outsider.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 0 {
		t.Fatalf("an outsider sees event chats: %v", items)
	}
}
