//go:build integration

package notify_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/testapp"
)

func inbox(t *testing.T, a *testapp.App, who testapp.SignedIn) testapp.Response {
	t.Helper()
	return a.Call("GET", "/me/notifications", who.Access, nil).Expect(t, 200, "")
}

func items(r testapp.Response) []map[string]any {
	out := []map[string]any{}
	for _, item := range r.Data["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func registerPhone(t *testing.T, a *testapp.App, who testapp.SignedIn, token string) {
	t.Helper()
	a.Call("PUT", "/sessions/current/push-token", who.Access, map[string]any{"token": token}).Expect(t, 200, "")
}

func pushesTo(a *testapp.App, token string) []notify.PushMessage {
	var out []notify.PushMessage
	for _, message := range a.Expo.Sent() {
		if message.To == token {
			out = append(out, message)
		}
	}
	return out
}

func TestAFollowLandsInTheInboxAndOnThePhone(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada Obi")
	bayo := a.SignUp("Bayo Lawal")
	phone := "ExponentPushToken[bayo-phone-0000000001]"
	registerPhone(t, a, bayo, phone)

	followed := a.Call("POST", "/people/"+bayo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	if followed.Queries > 8 {
		t.Fatalf("following took %d queries", followed.Queries)
	}
	a.DeliverPushes()

	page := inbox(t, a, bayo)
	if page.Queries > 3 {
		t.Fatalf("the inbox took %d queries", page.Queries)
	}
	got := items(page)
	if len(got) != 1 || page.Data["unreadCount"] != float64(1) {
		t.Fatalf("inbox: %v", page.Data)
	}
	first := got[0]
	actor := first["actor"].(map[string]any)
	if first["kind"] != "followed" || first["title"] != "Ada Obi" || actor["id"] != ada.UserID || first["readAt"] != nil {
		t.Fatalf("notification: %v", first)
	}

	pushes := pushesTo(a, phone)
	if len(pushes) != 1 {
		t.Fatalf("pushes: %v", a.Expo.Sent())
	}
	push := pushes[0]
	if push.Title != "Ada Obi" || *push.Badge != 1 || push.Data["kind"] != "followed" || push.Data["userId"] != ada.UserID || push.Data["notificationId"] != first["id"] {
		t.Fatalf("push: %+v", push)
	}

	// Unfollowing and following again doesn't tell them twice.
	a.Call("DELETE", "/people/"+bayo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/people/"+bayo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	a.DeliverPushes()
	if len(items(inbox(t, a, bayo))) != 1 || len(pushesTo(a, phone)) != 1 {
		t.Fatal("a second follow notified again")
	}

	// Ada's own inbox has nothing about her own action.
	if len(items(inbox(t, a, ada))) != 0 {
		t.Fatal("the follower was notified of their own follow")
	}
}

func TestOnlyTheOwnerCanReadOrMarkTheirNotifications(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	a.Call("POST", "/people/"+bayo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	id := items(inbox(t, a, bayo))[0]["id"].(string)

	// Ada marking Bayo's notification changes nothing.
	a.Call("POST", "/me/notifications/"+id+"/read", ada.Access, nil).Expect(t, 200, "")
	if inbox(t, a, bayo).Data["unreadCount"] != float64(1) {
		t.Fatal("someone else marked the notification read")
	}
	a.Call("GET", "/me/notifications", "", nil).Expect(t, 401, "UNAUTHORIZED")
	a.Call("POST", "/me/notifications/not-an-id/read", bayo.Access, nil).Expect(t, 404, "NOT_FOUND")

	read := a.Call("POST", "/me/notifications/"+id+"/read", bayo.Access, nil).Expect(t, 200, "")
	if read.Data["unreadCount"] != float64(0) {
		t.Fatalf("after reading: %v", read.Data)
	}
	if items(inbox(t, a, bayo))[0]["readAt"] == nil {
		t.Fatal("readAt wasn't set")
	}
}

func TestReadAllAndPaging(t *testing.T) {
	a := testapp.New(t)
	star := a.SignUp("Star")
	for range 5 {
		fan := a.SignUp("Fan")
		a.Call("POST", "/people/"+star.UserID+"/follow", fan.Access, nil).Expect(t, 200, "")
	}
	first := a.Call("GET", "/me/notifications?limit=3", star.Access, nil).Expect(t, 200, "")
	cursor, _ := first.Data["nextCursor"].(string)
	if len(items(first)) != 3 || cursor == "" || first.Data["unreadCount"] != float64(5) {
		t.Fatalf("first page: %v", first.Data)
	}
	second := a.Call("GET", "/me/notifications?limit=3&cursor="+cursor, star.Access, nil).Expect(t, 200, "")
	if len(items(second)) != 2 || second.Data["nextCursor"] != nil {
		t.Fatalf("second page: %v", second.Data)
	}
	seen := map[any]bool{}
	for _, item := range append(items(first), items(second)...) {
		if seen[item["id"]] {
			t.Fatal("a notification appeared on two pages")
		}
		seen[item["id"]] = true
	}
	a.Call("GET", "/me/notifications?limit=51", star.Access, nil).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("GET", "/me/notifications?cursor=junk", star.Access, nil).Expect(t, 400, "VALIDATION_FAILED")

	a.Call("POST", "/me/notifications/read-all", star.Access, nil).Expect(t, 200, "")
	if inbox(t, a, star).Data["unreadCount"] != float64(0) {
		t.Fatal("read-all left unread notifications")
	}
}

func TestAMutedTopicStillReachesTheInboxButNotThePhone(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	phone := "ExponentPushToken[bayo-muted-000000002]"
	registerPhone(t, a, bayo, phone)
	a.Call("PATCH", "/me/preferences", bayo.Access, map[string]any{"push": map[string]any{"social": false}}).Expect(t, 200, "")

	a.Call("POST", "/people/"+bayo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	a.DeliverPushes()
	if len(items(inbox(t, a, bayo))) != 1 {
		t.Fatal("a muted topic should still land in the inbox")
	}
	if len(pushesTo(a, phone)) != 0 {
		t.Fatal("a muted topic was pushed")
	}
}

func TestSignedOutAndDeadPhonesGetNoPushes(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	phone := "ExponentPushToken[bayo-gone-0000000003]"
	registerPhone(t, a, bayo, phone)
	a.Expo.Gone(phone)

	a.Call("POST", "/people/"+bayo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	a.DeliverPushes()
	var tokens int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM sessions WHERE id = $1 AND push_token_hash IS NOT NULL", bayo.SessionID).Scan(&tokens)
	if tokens != 0 {
		t.Fatal("a token Expo said is gone was kept")
	}

	// A signed-out phone gets nothing, even with a token on file.
	cleo := a.SignUp("Cleo")
	cleoPhone := "ExponentPushToken[cleo-phone-000000004]"
	registerPhone(t, a, cleo, cleoPhone)
	a.Call("POST", "/auth/signout", cleo.Access, map[string]any{"refreshToken": cleo.Refresh}).Expect(t, 200, "")
	a.Call("POST", "/people/"+cleo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	a.DeliverPushes()
	if len(pushesTo(a, cleoPhone)) != 0 {
		t.Fatal("a signed-out phone got a push")
	}
}

func TestNobodyHearsFromSomeoneTheyBlocked(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	a.Call("POST", "/people/"+ada.UserID+"/block", bayo.Access, nil).Expect(t, 200, "")

	tx, err := a.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	sent, err := a.Notify.Send(context.Background(), tx, notify.Notification{
		UserID: bayo.UserID, ActorID: ada.UserID, Kind: notify.KindFollowed, Title: "Ada", Body: "started following you.",
	})
	if err != nil || sent != 0 {
		t.Fatalf("sent %d across a block (err %v)", sent, err)
	}
}

func TestRemindersGoOnceAtTheChosenTime(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	start := time.Now().Add(10 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Reminder Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(4 * time.Hour).UTC().Format(time.RFC3339),
		"tiers": []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 10}}, "publish": true,
	}).Expect(t, 201, "")
	eventID := created.Data["event"].(map[string]any)["id"].(string)
	dateID := created.Data["date"].(map[string]any)["id"].(string)
	tierID := created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string)
	a.Call("POST", "/events/"+eventID+"/checkout", fan.Access, map[string]any{"dateId": dateID, "tierId": tierID, "quantity": 2}).Expect(t, 201, "")

	// The date is now 2 hours 50 minutes away: the 3-hour reminder is due.
	if _, err := a.Pool.Exec(context.Background(),
		"UPDATE event_occurrences SET starts_at = now() + interval '170 minutes', ends_at = now() + interval '410 minutes' WHERE id = $1", dateID); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the worker running twice sends it once
		if _, err := a.Notify.SendReminders(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	got := items(inbox(t, a, fan))
	if len(got) != 1 {
		t.Fatalf("reminders: %v", got)
	}
	if got[0]["kind"] != "event_reminder" || got[0]["title"] != "Reminder Night" || !strings.HasPrefix(got[0]["body"].(string), "It starts in 3 hours") || got[0]["eventId"] != eventID {
		t.Fatalf("reminder: %v", got[0])
	}

	// Turning reminders off for the event stops the next one.
	a.Call("PUT", "/events/"+eventID+"/reminder", fan.Access, map[string]any{"enabled": false, "offsetsMinutes": []int{30}}).Expect(t, 200, "")
	a.Pool.Exec(context.Background(), "UPDATE event_occurrences SET starts_at = now() + interval '25 minutes' WHERE id = $1", dateID)
	a.Notify.SendReminders(context.Background())
	if len(items(inbox(t, a, fan))) != 1 {
		t.Fatal("a reminder went out after they were turned off")
	}
}

func TestTicketsStaffAndAnnouncementsNotifyThePeopleInvolved(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host Person")
	fan := a.SignUp("Fan Person")
	friend := a.SignUp("Friend Person")
	start := time.Now().Add(10 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Notify Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(4 * time.Hour).UTC().Format(time.RFC3339),
		"tiers": []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 10}}, "publish": true,
	}).Expect(t, 201, "")
	eventID := created.Data["event"].(map[string]any)["id"].(string)
	dateID := created.Data["date"].(map[string]any)["id"].(string)
	tierID := created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string)

	// Door staff hear they were added, and who by.
	a.Call("POST", "/events/"+eventID+"/staff", host.Access, map[string]any{"userId": friend.UserID}).Expect(t, 200, "")
	staffNews := items(inbox(t, a, friend))
	if len(staffNews) != 1 || staffNews[0]["kind"] != "door_staff_added" || staffNews[0]["eventId"] != eventID ||
		!strings.HasPrefix(staffNews[0]["body"].(string), "Host Person added you") {
		t.Fatalf("staff notification: %v", staffNews)
	}

	// A sent ticket tells the recipient, and only them.
	bought := a.Call("POST", "/events/"+eventID+"/checkout", fan.Access, map[string]any{"dateId": dateID, "tierId": tierID, "quantity": 1}).Expect(t, 201, "")
	ticketID := bought.Data["order"].(map[string]any)["ticketIds"].([]any)[0].(string)
	sent := a.Call("POST", "/tickets/"+ticketID+"/send", fan.Access, map[string]any{"userId": friend.UserID}).Expect(t, 201, "")
	got := items(inbox(t, a, friend))
	if len(got) != 2 || got[0]["kind"] != "ticket_received" || got[0]["data"].(map[string]any)["transferId"] == nil ||
		!strings.HasPrefix(got[0]["body"].(string), "Fan Person sent you a ticket") {
		t.Fatalf("ticket notification: %v (send: %v)", got, sent.Data)
	}
	// A failed send tells nobody.
	a.Call("POST", "/tickets/"+ticketID+"/send", fan.Access, map[string]any{"userId": friend.UserID}).Expect(t, 409, "ALREADY_OFFERED")
	if len(items(inbox(t, a, friend))) != 2 {
		t.Fatal("a refused send still notified")
	}

	// An announcement reaches ticket holders once the worker sends it.
	a.Call("POST", "/events/"+eventID+"/announcements", host.Access, map[string]any{"message": "Doors open at 7."}).Expect(t, 201, "")
	// Past the short wait that groups a burst of updates into one message.
	a.Pool.Exec(context.Background(), "UPDATE event_updates SET created_at = now() - interval '5 minutes' WHERE event_id = $1", eventID)
	if _, err := a.Tickets.SendEventUpdates(context.Background()); err != nil {
		t.Fatal(err)
	}
	news := items(inbox(t, a, fan))
	if len(news) != 1 || news[0]["kind"] != "event_update" || news[0]["title"] != "Update: Notify Night" || news[0]["body"] != "Doors open at 7." {
		t.Fatalf("announcement: %v", news)
	}
	if len(items(inbox(t, a, host))) != 0 {
		t.Fatal("the host was notified of their own announcement")
	}
}

func TestDeletingAnAccountRemovesNotificationsThatNameThem(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada Gone")
	bayo := a.SignUp("Bayo")
	a.Call("POST", "/people/"+bayo.UserID+"/follow", ada.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/people/"+ada.UserID+"/follow", bayo.Access, nil).Expect(t, 200, "")

	a.Call("POST", "/me/deletion/code", ada.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/me/deletion", ada.Access, map[string]any{"code": a.Outbox.Code(t, ada.Email)}).Expect(t, 200, "")

	if got := items(inbox(t, a, bayo)); len(got) != 0 {
		t.Fatalf("a deleted person's name is still in someone's inbox: %v", got)
	}
	var left int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM notifications WHERE user_id = $1", ada.UserID).Scan(&left)
	if left != 0 {
		t.Fatal("the deleted person's own inbox was kept")
	}
}
