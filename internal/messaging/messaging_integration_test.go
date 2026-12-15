//go:build integration

package messaging_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/use-vera/backend/internal/testapp"
)

func start(t *testing.T, a *testapp.App, from, to testapp.SignedIn) string {
	t.Helper()
	opened := a.Call("POST", "/conversations/direct", from.Access, map[string]any{"userId": to.UserID}).Expect(t, 200, "")
	return opened.Data["conversation"].(map[string]any)["id"].(string)
}

func send(t *testing.T, a *testapp.App, from testapp.SignedIn, conversationID string, body map[string]any) map[string]any {
	t.Helper()
	sent := a.Call("POST", "/conversations/"+conversationID+"/messages", from.Access, body).Expect(t, 201, "")
	return sent.Data["message"].(map[string]any)
}

func conversations(t *testing.T, a *testapp.App, who testapp.SignedIn, query string) testapp.Response {
	t.Helper()
	return a.Call("GET", "/conversations"+query, who.Access, nil).Expect(t, 200, "")
}

func items(r testapp.Response) []map[string]any {
	out := []map[string]any{}
	for _, item := range r.Data["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func TestADirectConversationIsOnePerPair(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")

	first := start(t, a, ada, bayo)
	if again := start(t, a, ada, bayo); again != first {
		t.Fatal("opening twice made two conversations")
	}
	if theirs := start(t, a, bayo, ada); theirs != first {
		t.Fatal("the other person opened a second conversation")
	}
	// Nothing said yet: it isn't in either list.
	if len(items(conversations(t, a, ada, ""))) != 0 {
		t.Fatal("an empty conversation is listed")
	}

	a.Call("POST", "/conversations/direct", ada.Access, map[string]any{"userId": ada.UserID}).Expect(t, 400, "MESSAGE_SELF")
	a.Call("POST", "/conversations/direct", ada.Access, map[string]any{"userId": "00000000-0000-4000-8000-000000000000"}).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("POST", "/conversations/direct", ada.Access, map[string]any{"userId": "nope"}).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("POST", "/conversations/direct", ada.Access, map[string]any{"userId": bayo.UserID, "extra": 1}).Expect(t, 400, "UNKNOWN_FIELD")

	cleo := a.SignUp("Cleo")
	a.Call("POST", "/people/"+ada.UserID+"/block", cleo.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/conversations/direct", ada.Access, map[string]any{"userId": cleo.UserID}).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("POST", "/conversations/direct", cleo.Access, map[string]any{"userId": ada.UserID}).Expect(t, 404, "USER_NOT_FOUND")
}

func TestSendingReadingAndUnreadCounts(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada Obi")
	bayo := a.SignUp("Bayo Lawal")
	phone := "ExponentPushToken[bayo-dm-phone-00001]"
	a.Call("PUT", "/sessions/current/push-token", bayo.Access, map[string]any{"token": phone}).Expect(t, 200, "")
	id := start(t, a, ada, bayo)

	sent := a.Call("POST", "/conversations/"+id+"/messages", ada.Access, map[string]any{"body": "  Are you going tonight?  ", "clientId": "c-1"}).Expect(t, 201, "")
	if sent.Queries > 8 {
		t.Fatalf("sending took %d queries", sent.Queries)
	}
	message := sent.Data["message"].(map[string]any)
	if message["body"] != "Are you going tonight?" || message["sender"].(map[string]any)["id"] != ada.UserID || message["deleted"] != false {
		t.Fatalf("message: %v", message)
	}

	// A retried send returns the same message and changes nothing.
	again := a.Call("POST", "/conversations/"+id+"/messages", ada.Access, map[string]any{"body": "Are you going tonight?", "clientId": "c-1"}).Expect(t, 200, "")
	if again.Data["message"].(map[string]any)["id"] != message["id"] {
		t.Fatal("a retry posted a second message")
	}

	list := conversations(t, a, bayo, "")
	if list.Queries > 3 {
		t.Fatalf("the list took %d queries", list.Queries)
	}
	got := items(list)
	if len(got) != 1 || got[0]["unreadCount"] != float64(1) || list.Data["unreadConversations"] != float64(1) {
		t.Fatalf("bayo's list: %v", list.Data)
	}
	if got[0]["with"].(map[string]any)["id"] != ada.UserID || got[0]["lastMessage"].(map[string]any)["preview"] != "Are you going tonight?" {
		t.Fatalf("conversation: %v", got[0])
	}
	if mine := items(conversations(t, a, ada, "")); mine[0]["unreadCount"] != float64(0) {
		t.Fatal("the sender's own message counted as unread")
	}

	// One push for one message, and nothing in the notification inbox.
	a.DeliverPushes()
	var pushes int
	for _, push := range a.Expo.Sent() {
		if push.To == phone {
			pushes++
			if push.Title != "Ada Obi" || push.Body != "Are you going tonight?" || push.Data["conversationId"] != id || *push.Badge != 1 {
				t.Fatalf("push: %+v", push)
			}
		}
	}
	if pushes != 1 {
		t.Fatalf("%d pushes", pushes)
	}
	if inbox := a.Call("GET", "/me/notifications", bayo.Access, nil).Expect(t, 200, ""); len(inbox.Data["items"].([]any)) != 0 || inbox.Data["unreadCount"] != float64(0) {
		t.Fatalf("a message landed in the inbox: %v", inbox.Data)
	}

	thread := a.Call("GET", "/conversations/"+id, bayo.Access, nil).Expect(t, 200, "")
	if thread.Queries > 3 || thread.Data["canSend"] != true || len(thread.Data["messages"].([]any)) != 1 {
		t.Fatalf("thread (%d queries): %v", thread.Queries, thread.Data)
	}
	a.Call("POST", "/conversations/"+id+"/read", bayo.Access, nil).Expect(t, 200, "")
	unread := a.Call("GET", "/conversations/unread", bayo.Access, nil).Expect(t, 200, "")
	if unread.Data["conversations"] != float64(0) || unread.Data["messages"] != float64(0) {
		t.Fatalf("after reading: %v", unread.Data)
	}

	// Muted: still unread, no push.
	a.Call("PATCH", "/conversations/"+id, bayo.Access, map[string]any{"muted": true}).Expect(t, 200, "")
	send(t, a, ada, id, map[string]any{"body": "Hello?"})
	a.DeliverPushes()
	if len(a.Expo.Sent()) != 1 {
		t.Fatal("a muted conversation pushed")
	}
	if items(conversations(t, a, bayo, ""))[0]["unreadCount"] != float64(1) {
		t.Fatal("a muted message should still count as unread")
	}
}

func TestOnlyMembersAndSendersCanTouchMessages(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	cleo := a.SignUp("Cleo")
	id := start(t, a, ada, bayo)
	message := send(t, a, ada, id, map[string]any{"body": "Just us"})
	path := "/conversations/" + id + "/messages/" + message["id"].(string)

	a.Call("GET", "/conversations/"+id, cleo.Access, nil).Expect(t, 404, "CONVERSATION_NOT_FOUND")
	a.Call("POST", "/conversations/"+id+"/messages", cleo.Access, map[string]any{"body": "Let me in"}).Expect(t, 404, "CONVERSATION_NOT_FOUND")
	a.Call("POST", "/conversations/"+id+"/read", cleo.Access, nil).Expect(t, 404, "CONVERSATION_NOT_FOUND")
	a.Call("PATCH", "/conversations/"+id, cleo.Access, map[string]any{"muted": true}).Expect(t, 404, "CONVERSATION_NOT_FOUND")
	a.Call("PATCH", path, cleo.Access, map[string]any{"body": "hacked"}).Expect(t, 404, "MESSAGE_NOT_FOUND")
	a.Call("DELETE", path, cleo.Access, nil).Expect(t, 404, "MESSAGE_NOT_FOUND")
	// The other member can't change it either.
	a.Call("PATCH", path, bayo.Access, map[string]any{"body": "hacked"}).Expect(t, 404, "MESSAGE_NOT_FOUND")
	a.Call("DELETE", path, bayo.Access, nil).Expect(t, 404, "MESSAGE_NOT_FOUND")
	a.Call("GET", "/conversations/not-an-id", ada.Access, nil).Expect(t, 404, "CONVERSATION_NOT_FOUND")
	a.Call("GET", "/conversations", "", nil).Expect(t, 401, "UNAUTHORIZED")

	edited := a.Call("PATCH", path, ada.Access, map[string]any{"body": "Just the two of us"}).Expect(t, 200, "").Data["message"].(map[string]any)
	if edited["body"] != "Just the two of us" || edited["editedAt"] == nil {
		t.Fatalf("edit: %v", edited)
	}
	a.Call("PATCH", path, ada.Access, map[string]any{"body": "   "}).Expect(t, 400, "VALIDATION_FAILED")
	unsent := a.Call("DELETE", path, ada.Access, nil).Expect(t, 200, "").Data["message"].(map[string]any)
	if unsent["deleted"] != true || unsent["body"] != "" {
		t.Fatalf("unsend: %v", unsent)
	}
	a.Call("DELETE", path, ada.Access, nil).Expect(t, 200, "") // twice is fine
	a.Call("PATCH", path, ada.Access, map[string]any{"body": "back again"}).Expect(t, 404, "MESSAGE_NOT_FOUND")
}

func TestMessageRules(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	id := start(t, a, ada, bayo)
	other := start(t, a, ada, host)
	elsewhere := send(t, a, ada, other, map[string]any{"body": "elsewhere"})
	path := "/conversations/" + id + "/messages"

	a.Call("POST", path, ada.Access, map[string]any{"body": ""}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("POST", path, ada.Access, map[string]any{"body": strings.Repeat("a", 2001)}).Expect(t, 400, "VALIDATION_FAILED")
	send(t, a, ada, id, map[string]any{"body": strings.Repeat("é", 2000)})
	a.Call("POST", path, ada.Access, map[string]any{"body": "hi", "clientId": "has spaces"}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("POST", path, ada.Access, map[string]any{"body": "hi", "replyToId": elsewhere["id"]}).Expect(t, 400, "REPLY_NOT_FOUND")
	// A client id already used in another conversation isn't a retry.
	send(t, a, ada, other, map[string]any{"body": "first", "clientId": "shared-id"})
	a.Call("POST", path, ada.Access, map[string]any{"body": "second", "clientId": "shared-id"}).Expect(t, 409, "CLIENT_ID_REUSED")

	start := time.Now().Add(10 * 24 * time.Hour)
	event := func(publish bool) string {
		created := a.Call("POST", "/events", host.Access, map[string]any{
			"name": "Card Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
			"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(4 * time.Hour).UTC().Format(time.RFC3339),
			"tiers": []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 10}}, "publish": publish,
		}).Expect(t, 201, "")
		return created.Data["event"].(map[string]any)["id"].(string)
	}
	a.Call("POST", path, ada.Access, map[string]any{"eventId": event(false)}).Expect(t, 400, "EVENT_NOT_FOUND")
	published := event(true)
	card := send(t, a, ada, id, map[string]any{"eventId": published})
	shared := card["event"].(map[string]any)
	if shared["name"] != "Card Night" || card["body"] != "" || shared["status"] != "published" ||
		shared["startsAt"] == nil || shared["endsAt"] == nil {
		t.Fatalf("event card: %v", card)
	}
	// The card carries the event's date, so apps can tell upcoming, live and over apart.
	ends, err := time.Parse(time.RFC3339, shared["endsAt"].(string))
	if err != nil || !ends.Equal(start.Add(4*time.Hour).Truncate(time.Second)) {
		t.Fatalf("card endsAt %v (%v)", shared["endsAt"], err)
	}
	first := send(t, a, bayo, id, map[string]any{"body": "Is it good?", "replyToId": card["id"]})
	if first["replyTo"].(map[string]any)["id"] != card["id"] {
		t.Fatalf("reply: %v", first)
	}
}

func TestABlockClosesTheConversationButKeepsItReadable(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	id := start(t, a, ada, bayo)
	send(t, a, ada, id, map[string]any{"body": "Hi"})

	a.Call("POST", "/people/"+ada.UserID+"/block", bayo.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/conversations/"+id+"/messages", ada.Access, map[string]any{"body": "Hello?"}).Expect(t, 403, "CONVERSATION_CLOSED")
	a.Call("POST", "/conversations/"+id+"/messages", bayo.Access, map[string]any{"body": "Bye"}).Expect(t, 403, "CONVERSATION_CLOSED")
	thread := a.Call("GET", "/conversations/"+id, ada.Access, nil).Expect(t, 200, "")
	if thread.Data["canSend"] != false || len(thread.Data["messages"].([]any)) != 1 {
		t.Fatalf("thread after a block: %v", thread.Data)
	}
}

func TestPagingAndSearch(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo Zebra")
	cleo := a.SignUp("Cleo Yak")
	id := start(t, a, ada, bayo)
	for i := range 5 {
		send(t, a, ada, id, map[string]any{"body": fmt.Sprintf("message %d", i)})
	}
	send(t, a, ada, start(t, a, ada, cleo), map[string]any{"body": "hi cleo"})

	page := a.Call("GET", "/conversations/"+id+"?limit=2", ada.Access, nil).Expect(t, 200, "")
	messages := page.Data["messages"].([]any)
	if len(messages) != 2 || messages[0].(map[string]any)["body"] != "message 4" {
		t.Fatalf("first page: %v", messages)
	}
	cursor := page.Data["nextCursor"].(string)
	older := a.Call("GET", "/conversations/"+id+"?limit=2&cursor="+cursor, ada.Access, nil).Expect(t, 200, "").Data["messages"].([]any)
	if older[0].(map[string]any)["body"] != "message 2" {
		t.Fatalf("second page: %v", older)
	}

	// The most recent conversation comes first; search finds by name.
	all := items(conversations(t, a, ada, ""))
	if len(all) != 2 || all[0]["with"].(map[string]any)["id"] != cleo.UserID {
		t.Fatalf("order: %v", all)
	}
	found := items(conversations(t, a, ada, "?q=zeb"))
	if len(found) != 1 || found[0]["id"] != id {
		t.Fatalf("search: %v", found)
	}
	// Wildcards in a search are just characters.
	if len(items(conversations(t, a, ada, "?q=%25"))) != 0 {
		t.Fatal("% matched everything")
	}
}

func TestOpenAppsHearMessagesLive(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	cleo := a.SignUp("Cleo")
	id := start(t, a, ada, bayo)

	bayoSocket := open(t, a, base, bayo)
	bayoSocket.send(map[string]any{"type": "subscribe", "topic": "conversation:" + id})
	if got := bayoSocket.next(); got["type"] != "subscribed" {
		t.Fatalf("subscribe: %v", got)
	}
	cleoSocket := open(t, a, base, cleo)
	cleoSocket.send(map[string]any{"type": "subscribe", "topic": "conversation:" + id})
	if got := cleoSocket.next(); got["code"] != "UNKNOWN_TOPIC" {
		t.Fatalf("an outsider joined the conversation: %v", got)
	}

	message := send(t, a, ada, id, map[string]any{"body": "Live!"})
	seen := map[string]map[string]any{}
	for range 2 {
		got := bayoSocket.next()
		seen[got["type"].(string)] = got
	}
	created := seen["message.created"]
	if created == nil || created["data"].(map[string]any)["id"] != message["id"] {
		t.Fatalf("message.created: %v", seen)
	}
	updated := seen["conversation.updated"]
	if updated == nil || updated["topic"] != "user:"+bayo.UserID || updated["data"].(map[string]any)["unreadCount"] != float64(1) {
		t.Fatalf("conversation.updated: %v", seen)
	}

	a.Call("DELETE", "/conversations/"+id+"/messages/"+message["id"].(string), ada.Access, nil).Expect(t, 200, "")
	if got := bayoSocket.next(); got["type"] != "message.deleted" || got["data"].(map[string]any)["body"] != "" {
		t.Fatalf("message.deleted: %v", got)
	}
}

func TestDeletingAnAccountUnsendsTheirMessages(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada Gone")
	bayo := a.SignUp("Bayo")
	id := start(t, a, ada, bayo)
	send(t, a, ada, id, map[string]any{"body": "Something personal"})

	a.Call("POST", "/me/deletion/code", ada.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/me/deletion", ada.Access, map[string]any{"code": a.Outbox.Code(t, ada.Email)}).Expect(t, 200, "")

	thread := a.Call("GET", "/conversations/"+id, bayo.Access, nil).Expect(t, 200, "")
	message := thread.Data["messages"].([]any)[0].(map[string]any)
	if message["body"] != "" || message["deleted"] != true || thread.Data["canSend"] != false {
		t.Fatalf("after deletion: %v", thread.Data)
	}
	if with := thread.Data["conversation"].(map[string]any)["with"].(map[string]any); with["fullName"] != "Deleted user" {
		t.Fatalf("the other person: %v", with)
	}
}

// ---- a small socket client ----

type socket struct {
	t    *testing.T
	conn *websocket.Conn
}

func open(t *testing.T, a *testapp.App, base string, who testapp.SignedIn) *socket {
	t.Helper()
	ticket := a.Call("POST", "/realtime/ticket", who.Access, nil).Expect(t, 200, "").Data["ticket"].(string)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/v2/realtime?ticket="+ticket, nil)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	s := &socket{t: t, conn: conn}
	if ready := s.next(); ready["type"] != "ready" {
		t.Fatalf("first message: %v", ready)
	}
	return s
}

func (s *socket) send(message map[string]any) {
	s.t.Helper()
	encoded, _ := json.Marshal(message)
	if err := s.conn.Write(context.Background(), websocket.MessageText, encoded); err != nil {
		s.t.Fatalf("sending: %v", err)
	}
}

func (s *socket) next() map[string]any {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, raw, err := s.conn.Read(ctx)
	if err != nil {
		s.t.Fatalf("reading: %v", err)
	}
	var message map[string]any
	json.Unmarshal(raw, &message)
	return message
}

func TestRetriesRacingEachOtherPostOnce(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	id := start(t, a, ada, bayo)

	const tries = 8
	results := make(chan testapp.Response, tries)
	for range tries {
		go func() {
			results <- a.Call("POST", "/conversations/"+id+"/messages", ada.Access, map[string]any{"body": "double tap", "clientId": "race-1"})
		}()
	}
	ids := map[any]bool{}
	for range tries {
		r := <-results
		if r.Status != 201 && r.Status != 200 {
			t.Fatalf("a retry failed: %d %s", r.Status, r.Code)
		}
		ids[r.Data["message"].(map[string]any)["id"]] = true
	}
	if len(ids) != 1 {
		t.Fatalf("%d different messages for one client id", len(ids))
	}
	if got := items(conversations(t, a, bayo, ""))[0]["unreadCount"]; got != float64(1) {
		t.Fatalf("unread %v after racing retries", got)
	}
}
