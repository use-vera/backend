//go:build integration

package tickets_test

import (
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func TestFriendsGoingOnTheEventPage(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	me := a.SignUp("Viewer")
	ada := a.SignUp("Ada Friend")
	bola := a.SignUp("Bola Private")
	stranger := a.SignUp("Stranger")
	e := newEvent(t, a, host, []map[string]any{{"name": "Free", "priceKobo": 0, "quantity": 20}}, nil)
	for _, who := range []testapp.SignedIn{ada, bola, stranger} {
		a.Call("POST", "/events/"+e.id+"/checkout", who.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 1}).Expect(t, 201, "")
	}
	for _, who := range []testapp.SignedIn{ada, bola} {
		a.Call("POST", "/people/"+who.UserID+"/follow", me.Access, nil).Expect(t, 200, "")
	}
	// Bola doesn't share where she goes.
	a.Call("PATCH", "/me/preferences", bola.Access, map[string]any{"shareActivity": false}).Expect(t, 200, "")

	friends := func(token string) map[string]any {
		page := a.Call("GET", "/events/"+e.id, token, nil).Expect(t, 200, "")
		if page.Queries > 1 {
			t.Fatalf("the event page took %d queries", page.Queries)
		}
		return page.Data["viewer"].(map[string]any)["friendsGoing"].(map[string]any)
	}
	got := friends(me.Access)
	people := got["people"].([]any)
	if got["count"] != float64(1) || len(people) != 1 || people[0].(map[string]any)["id"] != ada.UserID {
		t.Fatalf("friends going: %v", got)
	}
	// Signed out, or following nobody: nobody.
	if got := friends(""); got["count"] != float64(0) {
		t.Fatalf("signed out: %v", got)
	}
	if got := friends(stranger.Access); got["count"] != float64(0) {
		t.Fatalf("a stranger's view: %v", got)
	}
	// Home shows the same friend's face.
	home := a.Call("GET", "/home", me.Access, nil).Expect(t, 200, "").Data["friendsGoing"].([]any)
	if len(home) != 1 {
		t.Fatalf("home's friends going: %v", home)
	}
	faces := home[0].(map[string]any)["friends"].([]any)
	if len(faces) != 1 || faces[0].(map[string]any)["id"] != ada.UserID {
		t.Fatalf("home's faces: %v", faces)
	}
}

// A friend going to a later date of a repeating event still shows on Home,
// at the date they're going to.
func TestHomeShowsAFriendOnALaterDate(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	me := a.SignUp("Viewer")
	ada := a.SignUp("Ada Friend")
	e := newEvent(t, a, host, []map[string]any{{"name": "Free", "priceKobo": 0, "quantity": 20}}, map[string]any{
		"recurrence": map[string]any{"kind": "weekly", "until": time.Now().AddDate(0, 0, 18).Format(time.DateOnly)},
	})
	if e.secondDateID == "" {
		t.Fatal("the event has no second date")
	}
	a.Call("POST", "/events/"+e.id+"/checkout", ada.Access, map[string]any{"dateId": e.secondDateID, "tierId": e.tiers[0], "quantity": 1}).Expect(t, 201, "")
	a.Call("POST", "/people/"+ada.UserID+"/follow", me.Access, nil).Expect(t, 200, "")

	home := a.Call("GET", "/home", me.Access, nil).Expect(t, 200, "").Data["friendsGoing"].([]any)
	if len(home) != 1 || home[0].(map[string]any)["dateId"] != e.secondDateID {
		t.Fatalf("home's friends going: %v", home)
	}
}
