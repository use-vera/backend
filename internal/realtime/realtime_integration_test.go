//go:build integration

package realtime_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/use-vera/backend/internal/realtime"
	"github.com/use-vera/backend/internal/testapp"
)

type socket struct {
	t    *testing.T
	conn *websocket.Conn
}

func ticket(t *testing.T, a *testapp.App, who testapp.SignedIn) string {
	t.Helper()
	return a.Call("POST", "/realtime/ticket", who.Access, nil).Expect(t, 200, "").Data["ticket"].(string)
}

func dial(t *testing.T, base, ticket string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(base, "http") + "/v2/realtime?ticket=" + ticket
	return websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
}

// open connects as someone and waits for "ready".
func open(t *testing.T, a *testapp.App, base string, who testapp.SignedIn) *socket {
	t.Helper()
	conn, _, err := dial(t, base, ticket(t, a, who), nil)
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.conn.Write(ctx, websocket.MessageText, encoded); err != nil {
		s.t.Fatalf("sending: %v", err)
	}
}

// next waits for the next message.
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

// nothingBefore asserts nothing reached the socket since the last read, by
// publishing a marker to its own topic: events arrive in commit order, so
// anything that leaked would come before the marker.
func (s *socket) nothingBefore(a *testapp.App, ownerID string) {
	s.t.Helper()
	publish(s.t, a, true, realtime.Event{Topic: realtime.UserTopic(ownerID), Type: "marker"})
	if got := s.next(); got["type"] != "marker" {
		s.t.Fatalf("expected nothing, got %v", got)
	}
}

func publish(t *testing.T, a *testapp.App, commit bool, events ...realtime.Event) {
	t.Helper()
	tx, err := a.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := realtime.NewPublisher().Publish(context.Background(), tx, events...); err != nil {
		t.Fatal(err)
	}
	if commit {
		if err := tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestATicketOpensOneSocketOnce(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	ada := a.SignUp("Ada")

	a.Call("POST", "/realtime/ticket", "", nil).Expect(t, 401, "UNAUTHORIZED")

	used := ticket(t, a, ada)
	conn, _, err := dial(t, base, used, nil)
	if err != nil {
		t.Fatalf("first use: %v", err)
	}
	defer conn.CloseNow()
	if _, response, err := dial(t, base, used, nil); err == nil || response == nil || response.StatusCode != 401 {
		t.Fatalf("a ticket opened a second socket (err %v)", err)
	}
	if _, response, err := dial(t, base, "made-up", nil); err == nil || response.StatusCode != 401 {
		t.Fatal("a made-up ticket opened a socket")
	}
	// A ticket can't be swapped for an access token in the URL.
	if _, response, err := dial(t, base, ada.Access, nil); err == nil || response.StatusCode != 401 {
		t.Fatal("an access token worked as a ticket")
	}
}

func TestOnlyVerasOwnWebPagesCanOpenASocket(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	ada := a.SignUp("Ada")

	if _, response, err := dial(t, base, ticket(t, a, ada), http.Header{"Origin": {"https://evil.example"}}); err == nil || response.StatusCode != 403 {
		t.Fatalf("another site's page opened a socket (err %v)", err)
	}
	conn, _, err := dial(t, base, ticket(t, a, ada), http.Header{"Origin": {"https://vera.app"}})
	if err != nil {
		t.Fatalf("vera.app: %v", err)
	}
	conn.CloseNow()
}

func TestNotificationsArriveOnTheRightSocketOnly(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	ada := a.SignUp("Ada Obi")
	bayo := a.SignUp("Bayo")
	cleo := a.SignUp("Cleo")
	bayoSocket := open(t, a, base, bayo)
	cleoSocket := open(t, a, base, cleo)

	a.Call("POST", "/people/"+bayo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	got := bayoSocket.next()
	data := got["data"].(map[string]any)
	if got["type"] != "notification.created" || got["topic"] != "user:"+bayo.UserID || data["kind"] != "followed" || data["title"] != "Ada Obi" || data["actorId"] != ada.UserID {
		t.Fatalf("event: %v", got)
	}
	cleoSocket.nothingBefore(a, cleo.UserID)
}

func TestNothingIsPublishedForAChangeThatRolledBack(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	ada := a.SignUp("Ada")
	s := open(t, a, base, ada)
	topic := realtime.UserTopic(ada.UserID)

	publish(t, a, false, realtime.Event{Topic: topic, Type: "rolled.back"})
	publish(t, a, true, realtime.Event{Topic: topic, Type: "committed"})
	if got := s.next(); got["type"] != "committed" {
		t.Fatalf("got %v; the rolled-back event leaked", got)
	}

	// Too big for NOTIFY: the client is told to refetch instead.
	publish(t, a, true, realtime.Event{Topic: topic, Type: "huge", Data: strings.Repeat("x", 9000)})
	if got := s.next(); got["type"] != "resync" || got["topic"] != topic {
		t.Fatalf("oversized event: %v", got)
	}
}

func TestTopicsNeedPermission(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	allowed := "11111111-1111-4111-8111-111111111111"
	a.Hub.Authorize("room", func(_ context.Context, userID, id string) (bool, error) {
		return userID == ada.UserID && id == allowed, nil
	})
	base := a.Serve()
	s := open(t, a, base, ada)

	for _, topic := range []string{"user:" + bayo.UserID, "nothing:" + allowed, "room:not-an-id", "room:22222222-2222-4222-8222-222222222222"} {
		s.send(map[string]any{"type": "subscribe", "topic": topic})
		if got := s.next(); got["type"] != "error" || got["code"] != "UNKNOWN_TOPIC" {
			t.Fatalf("subscribing to %s: %v", topic, got)
		}
	}
	// Someone else's own topic can't be heard either.
	publish(t, a, true, realtime.Event{Topic: realtime.UserTopic(bayo.UserID), Type: "private"})
	s.nothingBefore(a, ada.UserID)

	s.send(map[string]any{"type": "subscribe", "topic": "room:" + allowed})
	if got := s.next(); got["type"] != "subscribed" {
		t.Fatalf("allowed topic: %v", got)
	}
	publish(t, a, true, realtime.Event{Topic: "room:" + allowed, Type: "said", Data: map[string]string{"text": "hi"}})
	if got := s.next(); got["type"] != "said" {
		t.Fatalf("room event: %v", got)
	}

	s.send(map[string]any{"type": "unsubscribe", "topic": "room:" + allowed})
	if got := s.next(); got["type"] != "unsubscribed" {
		t.Fatalf("unsubscribe: %v", got)
	}
	publish(t, a, true, realtime.Event{Topic: "room:" + allowed, Type: "said"})
	s.nothingBefore(a, ada.UserID)

	s.send(map[string]any{"type": "dance"})
	if got := s.next(); got["code"] != "BAD_MESSAGE" {
		t.Fatalf("unknown message: %v", got)
	}

	// Bayo isn't allowed into the room at all.
	other := open(t, a, base, bayo)
	other.send(map[string]any{"type": "subscribe", "topic": "room:" + allowed})
	if got := other.next(); got["code"] != "UNKNOWN_TOPIC" {
		t.Fatalf("bayo joined: %v", got)
	}
}

func TestSigningOutClosesTheSocket(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	ada := a.SignUp("Ada")
	s := open(t, a, base, ada)

	a.Call("POST", "/auth/signout", ada.Access, map[string]any{"refreshToken": ada.Refresh}).Expect(t, 200, "")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err := s.conn.Read(ctx)
	if status := websocket.CloseStatus(err); status != 4001 {
		t.Fatalf("closed with %v (%v); want 4001", status, err)
	}
}

func TestShutdownTellsSocketsToReconnect(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve()
	ada := a.SignUp("Ada")
	s := open(t, a, base, ada)

	a.Hub.Shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err := s.conn.Read(ctx)
	if status := websocket.CloseStatus(err); status != websocket.StatusGoingAway {
		t.Fatalf("closed with %v; want going away", status)
	}
	if a.Hub.Connections() != 0 {
		t.Fatal("the hub still counts a closed socket")
	}
}

func TestASocketOutlivesTheServersRequestTimeouts(t *testing.T) {
	a := testapp.New(t)
	base := a.Serve() // read and write timeouts of 1 second
	ada := a.SignUp("Ada")
	s := open(t, a, base, ada)

	time.Sleep(2500 * time.Millisecond)
	publish(t, a, true, realtime.Event{Topic: realtime.UserTopic(ada.UserID), Type: "still.here"})
	if got := s.next(); got["type"] != "still.here" {
		t.Fatalf("after the timeouts: %v", got)
	}
}
