//go:build integration

package people_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func counts(data map[string]any) (followers, following float64) {
	return data["followersCount"].(float64), data["followingCount"].(float64)
}

func TestFollowingAndProfiles(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada Obi")
	bola := a.SignUp("Bola Ade")
	chidi := a.SignUp("Chidi Eze")
	adaHandle := a.SetHandle(ada)

	followed := a.Call("POST", "/people/"+ada.UserID+"/follow", bola.Access, nil).Expect(t, 200, "")
	if followed.Data["isFollowing"] != true {
		t.Fatalf("follow failed: %v", followed.Data)
	}
	if followers, _ := counts(followed.Data); followers != 1 {
		t.Fatalf("Ada should have 1 follower, has %v", followers)
	}
	// Following twice changes nothing.
	again := a.Call("POST", "/people/"+ada.UserID+"/follow", bola.Access, nil).Expect(t, 200, "")
	if followers, _ := counts(again.Data); followers != 1 {
		t.Fatal("a double follow was counted twice")
	}
	a.Call("POST", "/people/"+bola.UserID+"/follow", bola.Access, nil).Expect(t, 400, "FOLLOW_SELF")
	a.Call("POST", "/people/00000000-0000-0000-0000-000000000000/follow", bola.Access, nil).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("POST", "/people/nope/follow", bola.Access, nil).Expect(t, 404, "USER_NOT_FOUND")

	// Chidi follows Bola, so Bola is a mutual when Chidi looks at Ada.
	a.Call("POST", "/people/"+bola.UserID+"/follow", chidi.Access, nil).Expect(t, 200, "")
	profile := a.Call("GET", "/people/@"+adaHandle, chidi.Access, nil).Expect(t, 200, "")
	// Clients that encode the @ (encodeURIComponent) find the same person.
	if encoded := a.Call("GET", "/people/%40"+adaHandle, chidi.Access, nil).Expect(t, 200, ""); encoded.Data["person"].(map[string]any)["handle"] != adaHandle {
		t.Fatalf("by %%40handle: %v", encoded.Data)
	}
	person := profile.Data["person"].(map[string]any)
	mutuals := profile.Data["mutuals"].(map[string]any)
	if person["id"] != ada.UserID || mutuals["count"] != float64(1) || fmt.Sprint(mutuals["names"]) != "[Bola Ade]" {
		t.Fatalf("unexpected profile: %v", profile.Data)
	}
	if profile.Queries != 1 {
		t.Fatalf("a profile took %d queries; it needs 1", profile.Queries)
	}
	if _, leaked := person["email"]; leaked {
		t.Fatal("a public profile must not carry the email")
	}

	// The same profile by id, as Bola, who follows her.
	byID := a.Call("GET", "/people/"+ada.UserID, bola.Access, nil).Expect(t, 200, "")
	relationship := byID.Data["relationship"].(map[string]any)
	activity := byID.Data["activity"].(map[string]any)
	if relationship["isFollowing"] != true || relationship["isMe"] != false || activity["visible"] != true {
		t.Fatalf("Bola follows Ada and should see her activity: %v", byID.Data)
	}
	// A follower stops seeing it when she stops sharing.
	a.Call("PATCH", "/me/preferences", ada.Access, map[string]any{"shareActivity": false}).Expect(t, 200, "")
	hidden := a.Call("GET", "/people/"+ada.UserID, bola.Access, nil).Expect(t, 200, "")
	if hidden.Data["activity"].(map[string]any)["visible"] != false {
		t.Fatal("activity should be hidden once sharing is off")
	}

	unfollowed := a.Call("DELETE", "/people/"+ada.UserID+"/follow", bola.Access, nil).Expect(t, 200, "")
	if followers, _ := counts(unfollowed.Data); unfollowed.Data["isFollowing"] != false || followers != 0 {
		t.Fatalf("unfollow failed: %v", unfollowed.Data)
	}

	a.Call("GET", "/people/@nobody_has_this_handle", ada.Access, nil).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("GET", "/people/<script>", ada.Access, nil).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("GET", "/people/"+ada.UserID, "", nil).Expect(t, 401, "UNAUTHORIZED")
}

func TestBlocking(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	mallory := a.SignUp("Mallory")
	adaHandle := a.SetHandle(ada)
	malloryHandle := a.SetHandle(mallory)

	a.Call("POST", "/people/"+ada.UserID+"/follow", mallory.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/people/"+mallory.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")

	a.Call("POST", "/people/"+mallory.UserID+"/block", ada.Access, nil).Expect(t, 200, "")

	// Following ended both ways, and the counts agree.
	me := a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "").Data["user"].(map[string]any)
	if me["followersCount"] != float64(0) || me["followingCount"] != float64(0) {
		t.Fatalf("follows survived the block: %v", me)
	}

	// For Mallory, Ada doesn't exist.
	a.Call("GET", "/people/@"+adaHandle, mallory.Access, nil).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("GET", "/people/"+ada.UserID, mallory.Access, nil).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("POST", "/people/"+ada.UserID+"/follow", mallory.Access, nil).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("GET", "/people/"+ada.UserID+"/followers", mallory.Access, nil).Expect(t, 404, "USER_NOT_FOUND")
	if found := a.Call("GET", "/people/search?q="+adaHandle, mallory.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(found) != 0 {
		t.Fatal("a blocker showed up in the blocked person's search")
	}

	// Ada still sees enough of Mallory to unblock, and can't follow until she does.
	seen := a.Call("GET", "/people/@"+malloryHandle, ada.Access, nil).Expect(t, 200, "")
	if seen.Data["relationship"].(map[string]any)["blockedByYou"] != true {
		t.Fatal("Ada should see that she blocked Mallory")
	}
	a.Call("POST", "/people/"+mallory.UserID+"/follow", ada.Access, nil).Expect(t, 404, "USER_NOT_FOUND")

	blocked := a.Call("GET", "/me/blocks", ada.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(blocked) != 1 || blocked[0].(map[string]any)["id"] != mallory.UserID {
		t.Fatalf("block list: %v", blocked)
	}

	a.Call("POST", "/people/"+ada.UserID+"/block", ada.Access, nil).Expect(t, 400, "BLOCK_SELF")
	a.Call("DELETE", "/people/"+mallory.UserID+"/block", ada.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/people/@"+adaHandle, mallory.Access, nil).Expect(t, 200, "")
}

func TestFollowerListsPageAndSearch(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	names := []string{"Amaka One", "Bayo Two", "Chika Three", "Dayo Four", "Emeka Five"}
	for _, name := range names {
		fan := a.SignUp(name)
		a.Call("POST", "/people/"+host.UserID+"/follow", fan.Access, nil).Expect(t, 200, "")
	}

	var seen []string
	cursor := ""
	for page := 0; page < 5; page++ {
		path := "/people/" + host.UserID + "/followers?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		result := a.Call("GET", path, host.Access, nil).Expect(t, 200, "")
		if result.Queries > 3 {
			t.Fatalf("a followers page took %d queries", result.Queries)
		}
		for _, item := range result.Data["items"].([]any) {
			seen = append(seen, item.(map[string]any)["fullName"].(string))
		}
		next, _ := result.Data["nextCursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	// Newest first, each person once.
	if fmt.Sprint(seen) != "[Emeka Five Dayo Four Chika Three Bayo Two Amaka One]" {
		t.Fatalf("pages: %v", seen)
	}

	filtered := a.Call("GET", "/people/"+host.UserID+"/followers?q=chika", host.Access, nil).Expect(t, 200, "")
	if items := filtered.Data["items"].([]any); len(items) != 1 {
		t.Fatalf("search inside followers: %v", items)
	}
	// LIKE wildcards in a search are just characters.
	if items := a.Call("GET", "/people/"+host.UserID+"/followers?q=%25", host.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 0 {
		t.Fatalf("%% matched everything: %v", items)
	}

	a.Call("GET", "/people/"+host.UserID+"/followers?cursor=garbage", host.Access, nil).Expect(t, 400, "CURSOR_INVALID")
	a.Call("GET", "/people/"+host.UserID+"/followers?limit=500", host.Access, nil).Expect(t, 400, "VALIDATION_FAILED")

	following := a.Call("GET", "/people/"+host.UserID+"/following", host.Access, nil).Expect(t, 200, "")
	if len(following.Data["items"].([]any)) != 0 {
		t.Fatal("the host follows nobody")
	}
}

func TestSearchingForPeople(t *testing.T) {
	a := testapp.New(t)
	viewer := a.SignUp("Viewer")
	// Unique per run: the local database keeps people from earlier runs.
	surname := "Q" + strings.Trim(testapp.NewEmail()[5:13], "0123456789") + "zz"
	target := a.SignUp("Zainab " + surname)
	handle := a.SetHandle(target)

	byName := a.Call("GET", "/people/search?q="+strings.ToLower(surname), viewer.Access, nil).Expect(t, 200, "")
	if items := byName.Data["items"].([]any); len(items) == 0 || items[0].(map[string]any)["id"] != target.UserID {
		t.Fatalf("name search: %v", items)
	}
	if byName.Queries != 1 {
		t.Fatalf("search took %d queries", byName.Queries)
	}
	byHandle := a.Call("GET", "/people/search?q=@"+handle, viewer.Access, nil).Expect(t, 200, "")
	if items := byHandle.Data["items"].([]any); len(items) != 1 {
		t.Fatalf("handle search: %v", items)
	}

	// Email is never searchable.
	if items := a.Call("GET", "/people/search?q="+target.Email, viewer.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 0 {
		t.Fatal("search matched an email address")
	}
	// Too short to be useful returns nothing rather than everyone.
	if items := a.Call("GET", "/people/search?q=z", viewer.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 0 {
		t.Fatal("a one-letter search returned results")
	}

	var stored int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM users WHERE id = $1", target.UserID).Scan(&stored)
	if stored != 1 {
		t.Fatal("sanity: target missing")
	}
}

func TestSuggestedHosts(t *testing.T) {
	a := testapp.New(t)
	// A city of its own, so other tests' hosts don't crowd the list.
	city := fmt.Sprintf("Testville %d", time.Now().UnixNano())
	viewer := a.SignUp("Viewer")
	near := a.SignUp("Near Host")
	blocked := a.SignUp("Blocked Host")
	a.Call("PATCH", "/me", viewer.Access, map[string]any{"city": city}).Expect(t, 200, "")
	host := func(who testapp.SignedIn) {
		start := time.Now().Add(5 * 24 * time.Hour)
		a.Call("POST", "/events", who.Access, map[string]any{
			"name": "Night by " + who.UserID[:6], "address": "1 Street", "city": city, "latitude": 6.45, "longitude": 3.39,
			"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(3 * time.Hour).UTC().Format(time.RFC3339), "publish": true,
			"tiers": []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 10}},
		}).Expect(t, 201, "")
	}
	host(near)
	host(blocked)
	a.Call("POST", "/people/"+viewer.UserID+"/block", blocked.Access, nil).Expect(t, 200, "")

	suggested := func() []map[string]any {
		r := a.Call("GET", "/people/suggested?limit=5", viewer.Access, nil).Expect(t, 200, "")
		if r.Queries > 3 {
			t.Fatalf("suggestions took %d queries", r.Queries)
		}
		var out []map[string]any
		for _, item := range r.Data["items"].([]any) {
			out = append(out, item.(map[string]any))
			if item.(map[string]any)["id"] == blocked.UserID || item.(map[string]any)["id"] == viewer.UserID {
				t.Fatalf("suggested someone across a block, or themselves: %v", item)
			}
		}
		return out
	}
	// Hosts in the viewer's city come first, saying why.
	first := suggested()[0]
	if first["id"] != near.UserID || first["reason"] != "Hosting near you" || first["upcomingEventsCount"] != float64(1) {
		t.Fatalf("first suggestion: %v", first)
	}
	a.Call("POST", "/people/"+near.UserID+"/follow", viewer.Access, nil).Expect(t, 200, "")
	for _, item := range suggested() {
		if item["id"] == near.UserID {
			t.Fatal("someone already followed is still suggested")
		}
	}
}

func TestAProfileShowsEvents(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	friend := a.SignUp("Friend")
	stranger := a.SignUp("Stranger")
	start := time.Now().Add(5 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Profile Night", "address": "1 Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(3 * time.Hour).UTC().Format(time.RFC3339), "publish": true,
		"tiers": []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 10}},
	}).Expect(t, 201, "")
	eventID := created.Data["event"].(map[string]any)["id"].(string)
	a.Call("POST", "/events/"+eventID+"/checkout", fan.Access, map[string]any{
		"dateId": created.Data["date"].(map[string]any)["id"], "tierId": created.Data["tiers"].([]any)[0].(map[string]any)["id"],
	}).Expect(t, 201, "")
	a.Call("PATCH", "/me/preferences", fan.Access, map[string]any{"shareActivity": true}).Expect(t, 200, "")
	a.Call("POST", "/people/"+fan.UserID+"/follow", friend.Access, nil).Expect(t, 200, "")

	hosting := a.Call("GET", "/people/"+host.UserID, stranger.Access, nil).Expect(t, 200, "")
	if hosting.Queries > 3 {
		t.Fatalf("a profile took %d queries", hosting.Queries)
	}
	if events := hosting.Data["hosting"].([]any); len(events) != 1 || events[0].(map[string]any)["id"] != eventID {
		t.Fatalf("hosting: %v", hosting.Data["hosting"])
	}
	// A follower sees where they're going; someone else doesn't.
	seen := a.Call("GET", "/people/"+fan.UserID, friend.Access, nil).Expect(t, 200, "").Data["activity"].(map[string]any)
	if going := seen["going"].([]any); len(going) != 1 || going[0].(map[string]any)["id"] != eventID || seen["beenToCount"] != float64(0) {
		t.Fatalf("a follower's view: %v", seen)
	}
	hidden := a.Call("GET", "/people/"+fan.UserID, stranger.Access, nil).Expect(t, 200, "").Data["activity"].(map[string]any)
	if len(hidden["going"].([]any)) != 0 || hidden["beenToCount"] != nil || hidden["visible"] != false {
		t.Fatalf("a stranger's view: %v", hidden)
	}
}
