//go:build integration

package messaging_test

import (
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

// waitForSocketCheck lets open sockets run their periodic check (every
// 200 ms in tests), which refreshes blocks and re-checks topics.
func waitForSocketCheck() { time.Sleep(600 * time.Millisecond) }

func TestBlocksHoldInEventChats(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	host := a.SignUp("Host")
	ada, bayo := a.SignUp("Ada"), a.SignUp("Bayo")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, ada)
	attend(t, a, e, bayo)

	bayoSocket := open(t, a, base, bayo)
	bayoSocket.send(map[string]any{"type": "subscribe", "topic": "event:" + e.id})
	if got := bayoSocket.next(); got["type"] != "subscribed" {
		t.Fatalf("subscribe: %v", got)
	}
	chatSend(t, a, ada, e, map[string]any{"body": "before the block"}).Expect(t, 201, "")
	if got := bayoSocket.next(); got["data"].(map[string]any)["body"] != "before the block" {
		t.Fatalf("live before the block: %v", got)
	}

	a.Call("POST", "/people/"+bayo.UserID+"/block", ada.Access, nil).Expect(t, 200, "")
	waitForSocketCheck()
	chatSend(t, a, ada, e, map[string]any{"body": "after the block"}).Expect(t, 201, "")
	chatSend(t, a, host, e, map[string]any{"body": "from the host"}).Expect(t, 201, "")
	// Bayo's socket skips Ada's message and gets the host's.
	if got := bayoSocket.next(); got["data"].(map[string]any)["body"] != "from the host" {
		t.Fatalf("a blocked person's message arrived live: %v", got)
	}
	// And the history leaves out everything Ada wrote.
	for _, item := range a.Call("GET", "/events/"+e.id+"/chat", bayo.Access, nil).Expect(t, 200, "").Data["messages"].([]any) {
		if sender := item.(map[string]any)["sender"]; sender != nil && sender.(map[string]any)["id"] == ada.UserID {
			t.Fatalf("a blocked person's message is in the history: %v", item)
		}
	}
}

func TestABlockedSenderCantRewriteOldMessages(t *testing.T) {
	a := testapp.New(t)
	ada, bayo := a.SignUp("Ada"), a.SignUp("Bayo")
	id := start(t, a, ada, bayo)
	message := send(t, a, ada, id, map[string]any{"body": "Hi"})
	a.Call("POST", "/people/"+ada.UserID+"/block", bayo.Access, nil).Expect(t, 200, "")
	a.Call("PATCH", "/conversations/"+id+"/messages/"+message["id"].(string), ada.Access, map[string]any{"body": "something nasty"}).Expect(t, 404, "MESSAGE_NOT_FOUND")
}

func TestMentionsDontFlood(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada, bayo := a.SignUp("Ada"), a.SignUp("Bayo")
	e := hostEvent(t, a, host, true)
	attend(t, a, e, ada)
	attend(t, a, e, bayo)

	for range 3 {
		chatSend(t, a, ada, e, map[string]any{"body": "hey @bayo", "mentions": []string{bayo.UserID}}).Expect(t, 201, "")
	}
	mentions := 0
	for _, kind := range inboxKinds(t, a, bayo) {
		if kind == "event_chat_mention" {
			mentions++
		}
	}
	if mentions != 1 {
		t.Fatalf("three mentions in a row made %d notifications, want 1", mentions)
	}
	many := make([]string, 11)
	for i := range many {
		many[i] = bayo.UserID
	}
	chatSend(t, a, ada, e, map[string]any{"body": "everyone!", "mentions": many}).Expect(t, 400, "VALIDATION_FAILED")
}

func TestASocketLosesTopicsItCanNoLongerFollow(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	host := a.SignUp("Host")
	door := a.SignUp("Door")
	e := hostEvent(t, a, host, true)
	a.Call("POST", "/events/"+e.id+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")

	doorSocket := open(t, a, base, door)
	doorSocket.send(map[string]any{"type": "subscribe", "topic": "event:" + e.id})
	if got := doorSocket.next(); got["type"] != "subscribed" {
		t.Fatalf("subscribe: %v", got)
	}
	a.Call("DELETE", "/events/"+e.id+"/staff/"+door.UserID, host.Access, nil).Expect(t, 200, "")
	got := doorSocket.next()
	if got["type"] != "unsubscribed" || got["code"] != "ACCESS_ENDED" || got["topic"] != "event:"+e.id {
		t.Fatalf("after losing access: %v", got)
	}
	chatSend(t, a, host, e, map[string]any{"body": "staff only"}).Expect(t, 201, "")
	doorSocket.send(map[string]any{"type": "ping"})
	if got := doorSocket.next(); got["type"] != "pong" {
		t.Fatalf("a removed topic still delivered: %v", got)
	}
}
