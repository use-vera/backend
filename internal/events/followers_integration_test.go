//go:build integration

package events_test

import (
	"context"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

func TestFollowersHearWhenAHostPublishes(t *testing.T) {
	a := testapp.New(t)
	ctx := context.Background()
	host := a.SignUp("Ada Host")
	fan := a.SignUp("Fan")
	muted := a.SignUp("Muted")
	stranger := a.SignUp("Stranger")
	for _, who := range []testapp.SignedIn{fan, muted} {
		a.Call("POST", "/people/"+host.UserID+"/follow", who.Access, nil).Expect(t, 200, "")
	}
	phone := func(who testapp.SignedIn, token string) string {
		a.Call("PUT", "/sessions/current/push-token", who.Access, map[string]any{"token": token}).Expect(t, 200, "")
		return token
	}
	fanPhone := phone(fan, "ExponentPushToken[host-news-fan-"+fan.UserID[:8]+"]")
	mutedPhone := phone(muted, "ExponentPushToken[host-news-muted-"+muted.UserID[:8]+"]")
	prefs := a.Call("PATCH", "/me/preferences", muted.Access, map[string]any{"push": map[string]any{"hosts": false}}).Expect(t, 200, "")
	if prefs.Data["user"] == nil && prefs.Data["preferences"] == nil {
		t.Fatalf("preferences: %v", prefs.Data)
	}
	// Other tests' events, in the same database, aren't this test's news.
	if _, err := a.Pool.Exec(ctx, "UPDATE events SET followers_told_at = now() WHERE followers_told_at IS NULL"); err != nil {
		t.Fatal(err)
	}

	news := func(who testapp.SignedIn) (found []map[string]any) {
		for _, item := range a.Call("GET", "/me/notifications", who.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
			if n := item.(map[string]any); n["kind"] == "host_published" {
				found = append(found, n)
			}
		}
		return found
	}
	tell := func() {
		t.Helper()
		if _, err := a.Events.TellFollowers(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// A draft is the host's alone.
	id := a.Call("POST", "/events", host.Access, newEvent()).Expect(t, 201, "").Data["event"].(map[string]any)["id"].(string)
	tell()
	if len(news(fan)) != 0 {
		t.Fatal("followers were told about a draft")
	}

	a.Call("POST", "/events/"+id+"/publish", host.Access, nil).Expect(t, 200, "")
	tell()
	a.DeliverPushes()
	got := news(fan)
	if len(got) != 1 || got[0]["title"] != "Ada Host has a new event" || got[0]["eventId"] != id {
		t.Fatalf("the follower's inbox: %v", got)
	}
	if actor := got[0]["actor"].(map[string]any); actor["id"] != host.UserID {
		t.Fatalf("who did it: %v", actor)
	}
	if len(news(stranger)) != 0 || len(news(host)) != 0 {
		t.Fatal("someone who doesn't follow the host was told")
	}
	// The switch stops the push; the inbox still has it.
	if len(news(muted)) != 1 {
		t.Fatal("a muted follower should still see it in the inbox")
	}
	pushed := map[string]int{}
	for _, message := range a.Expo.Sent() {
		pushed[message.To]++
	}
	if pushed[fanPhone] != 1 || pushed[mutedPhone] != 0 {
		t.Fatalf("pushes: %v", pushed)
	}

	// Taking it down and putting it back isn't news again.
	a.Call("POST", "/events/"+id+"/unpublish", host.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/events/"+id+"/publish", host.Access, nil).Expect(t, 200, "")
	tell()
	if len(news(fan)) != 1 {
		t.Fatal("followers were told twice")
	}

	// A new event published in one go is.
	body := newEvent()
	body["publish"] = true
	a.Call("POST", "/events", host.Access, body).Expect(t, 201, "")
	tell()
	if len(news(fan)) != 2 {
		t.Fatal("followers weren't told about the second event")
	}
}
