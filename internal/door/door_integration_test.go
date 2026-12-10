//go:build integration

package door_test

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

type night struct {
	eventID, dateID string
	tierID          string
}

// tonight is an event whose door is open now: it started an hour ago.
func tonight(t *testing.T, a *testapp.App, host testapp.SignedIn, extra map[string]any) night {
	t.Helper()
	start := time.Now().Add(-time.Hour)
	body := map[string]any{
		"name": "Tonight", "address": "1 Door Street", "latitude": 6.45, "longitude": 3.39,
		"startsAt": iso(start), "endsAt": iso(start.Add(6 * time.Hour)), "publish": true,
		"tiers": []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 500}},
	}
	for k, v := range extra {
		body[k] = v
	}
	created := a.Call("POST", "/events", host.Access, body).Expect(t, 201, "")
	return night{
		eventID: created.Data["event"].(map[string]any)["id"].(string),
		dateID:  created.Data["date"].(map[string]any)["id"].(string),
		tierID:  created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string),
	}
}

type ticket struct{ id, code, barcode string }

// buy gets someone free tickets and reads them from their wallet.
func buy(t *testing.T, a *testapp.App, fan testapp.SignedIn, n night, quantity int) []ticket {
	t.Helper()
	a.Call("POST", "/events/"+n.eventID+"/checkout", fan.Access, map[string]any{"dateId": n.dateID, "tierId": n.tierID, "quantity": quantity}).Expect(t, 201, "")
	var out []ticket
	for _, d := range a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "").Data["dates"].([]any) {
		date := d.(map[string]any)
		if date["dateId"] != n.dateID {
			continue
		}
		for _, k := range date["tickets"].([]any) {
			tk := k.(map[string]any)
			out = append(out, ticket{id: tk["id"].(string), code: tk["code"].(string), barcode: tk["barcode"].(string)})
		}
	}
	return out
}

func scan(a *testapp.App, staff testapp.SignedIn, n night, body map[string]any) testapp.Response {
	return a.Call("POST", "/events/"+n.eventID+"/dates/"+n.dateID+"/check-in", staff.Access, body)
}

func TestOnlineCheckIn(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	door := a.SignUp("Door Staff")
	fan := a.SignUp("Ada Obi")
	stranger := a.SignUp("Stranger")
	n := tonight(t, a, host, nil)
	a.Call("POST", "/events/"+n.eventID+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")
	tickets := buy(t, a, fan, n, 2)

	in := scan(a, door, n, map[string]any{"barcode": tickets[0].barcode}).Expect(t, 200, "")
	if in.Data["admitted"] != true || in.Data["ticket"].(map[string]any)["name"] != "Ada Obi" {
		t.Fatalf("first scan: %v", in.Data)
	}
	// The happy path is one database statement.
	if in.Queries != 1 {
		t.Fatalf("an online check-in took %d queries; it should take 1", in.Queries)
	}

	again := scan(a, door, n, map[string]any{"barcode": tickets[0].barcode}).Expect(t, 200, "")
	if again.Data["admitted"] != false || again.Data["reason"] != "already_in" || again.Data["usedBy"] != "Door Staff" {
		t.Fatalf("second scan: %v", again.Data)
	}

	// A typed code works too, once.
	if typed := scan(a, door, n, map[string]any{"code": tickets[1].code}).Expect(t, 200, ""); typed.Data["admitted"] != true {
		t.Fatalf("typed code: %v", typed.Data)
	}

	// Forged and garbled codes never reach the database.
	forged := []byte(tickets[0].barcode)
	forged[5] ^= 1
	if r := scan(a, door, n, map[string]any{"barcode": string(forged)}).Expect(t, 200, ""); r.Data["reason"] != "forged" || r.Queries > 0 {
		t.Fatalf("forged: %v (%d queries)", r.Data, r.Queries)
	}

	// Someone not on the door can't check anyone in.
	more := buy(t, a, fan, n, 1)
	scan(a, stranger, n, map[string]any{"barcode": more[len(more)-1].barcode}).Expect(t, 403, "FORBIDDEN")

	// Another date's ticket is turned away at once.
	other := tonight(t, a, host, nil)
	otherTickets := buy(t, a, fan, other, 1)
	if r := scan(a, door, n, map[string]any{"barcode": otherTickets[0].barcode}).Expect(t, 200, ""); r.Data["reason"] != "wrong_date" {
		t.Fatalf("other date: %v", r.Data)
	}
}

func TestADoorOnlyOpensInItsWindow(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	// Doors open two hours before the start unless the organizer says otherwise.
	soon := time.Now().Add(90 * time.Minute)
	early := tonight(t, a, host, map[string]any{"startsAt": iso(soon), "endsAt": iso(soon.Add(3 * time.Hour))})
	if r := scan(a, host, early, map[string]any{"barcode": buy(t, a, fan, early, 1)[0].barcode}).Expect(t, 200, ""); r.Data["admitted"] != true {
		t.Fatalf("90 minutes before the start, with doors at 2 hours: %v", r.Data)
	}
	strict := tonight(t, a, host, map[string]any{"startsAt": iso(soon), "endsAt": iso(soon.Add(3 * time.Hour)), "doorOpensMinutes": 30})
	if r := scan(a, host, strict, map[string]any{"barcode": buy(t, a, fan, strict, 1)[0].barcode}).Expect(t, 200, ""); r.Data["reason"] != "too_early" {
		t.Fatalf("90 minutes before the start, with doors at 30 minutes: %v", r.Data)
	}
	// The organizer can change it; the event page says when doors open.
	a.Call("PATCH", "/events/"+strict.eventID, host.Access, map[string]any{"doorOpensMinutes": 120}).Expect(t, 200, "")
	page := a.Call("GET", "/events/"+strict.eventID, "", nil).Expect(t, 200, "")
	if page.Data["event"].(map[string]any)["doorOpensMinutes"] != float64(120) {
		t.Fatalf("door time on the page: %v", page.Data["event"])
	}
	a.Call("PATCH", "/events/"+strict.eventID, host.Access, map[string]any{"doorOpensMinutes": 2000}).Expect(t, 400, "VALIDATION_FAILED")

	start := time.Now().Add(3 * time.Hour)
	later := tonight(t, a, host, map[string]any{"startsAt": iso(start), "endsAt": iso(start.Add(3 * time.Hour))})
	tickets := buy(t, a, fan, later, 1)
	if r := scan(a, host, later, map[string]any{"barcode": tickets[0].barcode}).Expect(t, 200, ""); r.Data["reason"] != "too_early" {
		t.Fatalf("before the door opens: %v", r.Data)
	}
	// The wallet calls it upcoming, then expired once its date's door has shut.
	a.Pool.Exec(context.Background(), "UPDATE event_occurrences SET starts_at = now() - interval '20 hours', ends_at = now() - interval '10 hours' WHERE id = $1", later.dateID)
	if r := scan(a, host, later, map[string]any{"barcode": tickets[0].barcode}).Expect(t, 200, ""); r.Data["reason"] != "too_late" {
		t.Fatalf("after the door shuts: %v", r.Data)
	}
	past := a.Call("GET", "/me/tickets?when=past", fan.Access, nil).Expect(t, 200, "").Data["dates"].([]any)
	if len(past) != 1 || past[0].(map[string]any)["tickets"].([]any)[0].(map[string]any)["state"] != "expired" {
		t.Fatalf("the wallet should show the ticket expired: %v", past)
	}
}

func TestSendingATicketKillsTheOldBarcode(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	sender := a.SignUp("Sender")
	friend := a.SignUp("Friend")
	n := tonight(t, a, host, nil)
	old := buy(t, a, sender, n, 1)[0]

	offer := a.Call("POST", "/tickets/"+old.id+"/send", sender.Access, map[string]any{"userId": friend.UserID}).Expect(t, 201, "")
	transferID := offer.Data["transferId"].(string)
	a.Call("POST", "/tickets/"+old.id+"/send", sender.Access, map[string]any{"userId": friend.UserID}).Expect(t, 409, "ALREADY_OFFERED")
	incoming := a.Call("GET", "/me/transfers", friend.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(incoming) != 1 || incoming[0].(map[string]any)["incoming"] != true {
		t.Fatalf("incoming offers: %v", incoming)
	}
	// Only the recipient can accept.
	a.Call("POST", "/transfers/"+transferID+"/accept", sender.Access, nil).Expect(t, 404, "TRANSFER_NOT_FOUND")
	accepted := a.Call("POST", "/transfers/"+transferID+"/accept", friend.Access, nil).Expect(t, 200, "")
	fresh := accepted.Data["tickets"].([]any)[0].(map[string]any)
	if fresh["barcode"] == old.barcode || fresh["code"] == old.code {
		t.Fatal("the ticket kept its barcode or code after changing hands")
	}

	// The sender's screenshot is dead; the friend's ticket works.
	if r := scan(a, host, n, map[string]any{"barcode": old.barcode}).Expect(t, 200, ""); r.Data["reason"] != "old_barcode" {
		t.Fatalf("old barcode: %v", r.Data)
	}
	if r := scan(a, host, n, map[string]any{"code": old.code}).Expect(t, 200, ""); r.Data["admitted"] != false {
		t.Fatal("the old code still worked")
	}
	if r := scan(a, host, n, map[string]any{"barcode": fresh["barcode"]}).Expect(t, 200, ""); r.Data["admitted"] != true {
		t.Fatalf("the new holder's ticket: %v", r.Data)
	}
	a.Call("GET", "/tickets/"+old.id, sender.Access, nil).Expect(t, 404, "TICKET_NOT_FOUND")
}

func TestOfflineCheckIn(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	door := a.SignUp("Door")
	fan := a.SignUp("Fan")
	n := tonight(t, a, host, nil)
	a.Call("POST", "/events/"+n.eventID+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")
	tickets := buy(t, a, fan, n, 5)

	// Two door phones register and download the list.
	phoneA := a.Call("POST", "/events/"+n.eventID+"/check-in/devices", door.Access, map[string]any{"name": "Gate A"}).Expect(t, 201, "").Data["device"].(map[string]any)["id"].(string)
	phoneB := a.Call("POST", "/events/"+n.eventID+"/check-in/devices", host.Access, map[string]any{"name": "Gate B"}).Expect(t, 201, "").Data["device"].(map[string]any)["id"].(string)
	roster := a.Call("GET", "/events/"+n.eventID+"/dates/"+n.dateID+"/roster", door.Access, nil).Expect(t, 200, "")
	if len(roster.Data["tickets"].([]any)) != 5 || roster.Data["verificationKey"] == "" || roster.Data["full"] != true {
		t.Fatalf("roster: %v", roster.Data)
	}
	if roster.Queries > 3 {
		t.Fatalf("the roster took %d queries", roster.Queries)
	}
	since := roster.Data["since"].(string)

	// Phone A scans three tickets offline; phone B scans one of the same and
	// another. Then they come back online, A first.
	at := time.Now().Add(-10 * time.Minute)
	upload := func(token, device string, scans []map[string]any) map[string]map[string]any {
		r := a.Call("POST", "/events/"+n.eventID+"/dates/"+n.dateID+"/check-ins", token, map[string]any{"deviceId": device, "scans": scans}).Expect(t, 200, "")
		out := map[string]map[string]any{}
		for _, x := range r.Data["results"].([]any) {
			res := x.(map[string]any)
			out[res["clientScanId"].(string)] = res
		}
		if r.Queries > 2 {
			t.Fatalf("an upload took %d queries", r.Queries)
		}
		return out
	}
	batchA := []map[string]any{
		{"clientScanId": "a-1", "barcode": tickets[0].barcode, "scannedAt": iso(at)},
		{"clientScanId": "a-2", "barcode": tickets[1].barcode, "scannedAt": iso(at.Add(time.Minute))},
		{"clientScanId": "a-3", "barcode": tickets[2].barcode, "scannedAt": iso(at.Add(2 * time.Minute))},
		{"clientScanId": "a-4", "barcode": "not-a-ticket", "scannedAt": iso(at)},
	}
	resultA := upload(door.Access, phoneA, batchA)
	for _, id := range []string{"a-1", "a-2", "a-3"} {
		if resultA[id]["outcome"] != "admitted" {
			t.Fatalf("phone A %s: %v", id, resultA[id])
		}
	}
	if resultA["a-4"]["reason"] != "forged" {
		t.Fatalf("garbage: %v", resultA["a-4"])
	}

	// The connection dropped before A saw the answer; it sends the batch again. Nothing changes.
	again := upload(door.Access, phoneA, batchA)
	if again["a-1"]["outcome"] != "admitted" {
		t.Fatalf("re-upload: %v", again["a-1"])
	}

	// Phone B also let ticket 0 in, offline: that's a duplicate, recorded for review.
	resultB := upload(host.Access, phoneB, []map[string]any{
		{"clientScanId": "b-1", "barcode": tickets[0].barcode, "scannedAt": iso(at.Add(30 * time.Second))},
		{"clientScanId": "b-2", "barcode": tickets[3].barcode, "scannedAt": iso(at.Add(time.Minute))},
		{"clientScanId": "b-3", "barcode": tickets[3].barcode, "scannedAt": iso(at.Add(2 * time.Minute))},
	})
	if resultB["b-1"]["outcome"] != "duplicate" || resultB["b-2"]["outcome"] != "admitted" || resultB["b-3"]["outcome"] != "duplicate" {
		t.Fatalf("phone B: %v", resultB)
	}
	// A code typed in at a door with no signal counts like a scan; a code
	// that isn't this date's is rejected as unknown.
	typed := upload(host.Access, phoneB, []map[string]any{
		{"clientScanId": "b-4", "code": strings.ToLower(tickets[4].code), "scannedAt": iso(at.Add(3 * time.Minute))},
		{"clientScanId": "b-5", "code": tickets[4].code, "scannedAt": iso(at.Add(4 * time.Minute))},
		{"clientScanId": "b-6", "code": "NOPE1234", "scannedAt": iso(at.Add(4 * time.Minute))},
	})
	if typed["b-4"]["outcome"] != "admitted" || typed["b-5"]["outcome"] != "duplicate" || typed["b-6"]["reason"] != "unknown_ticket" {
		t.Fatalf("typed codes: %v", typed)
	}

	conflicts := a.Call("GET", "/events/"+n.eventID+"/dates/"+n.dateID+"/check-in/conflicts", host.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(conflicts) != 4 {
		t.Fatalf("conflicts: %v", conflicts)
	}

	// The phones catch up on each other's scans with a small sync.
	delta := a.Call("GET", "/events/"+n.eventID+"/dates/"+n.dateID+"/roster?since="+url.QueryEscape(since), door.Access, nil).Expect(t, 200, "")
	if delta.Data["full"] != false || delta.Data["checkedIn"] != float64(5) || len(delta.Data["tickets"].([]any)) != 5 {
		t.Fatalf("delta: full=%v checkedIn=%v tickets=%d", delta.Data["full"], delta.Data["checkedIn"], len(delta.Data["tickets"].([]any)))
	}

	// A switched-off phone's uploads are refused; a stranger can't read the list.
	a.Call("DELETE", "/events/"+n.eventID+"/check-in/devices/"+phoneB, host.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/events/"+n.eventID+"/dates/"+n.dateID+"/check-ins", host.Access, map[string]any{"deviceId": phoneB,
		"scans": []map[string]any{{"clientScanId": "b-9", "barcode": tickets[1].barcode, "scannedAt": iso(at)}}}).Expect(t, 403, "FORBIDDEN")
	stranger := a.SignUp("Stranger")
	a.Call("GET", "/events/"+n.eventID+"/dates/"+n.dateID+"/roster", stranger.Access, nil).Expect(t, 403, "FORBIDDEN")
	// A phone clock running ahead is caught.
	a.Call("POST", "/events/"+n.eventID+"/dates/"+n.dateID+"/check-ins", door.Access, map[string]any{"deviceId": phoneA,
		"scans": []map[string]any{{"clientScanId": "a-9", "barcode": tickets[1].barcode, "scannedAt": iso(time.Now().Add(time.Hour))}}}).Expect(t, 400, "VALIDATION_FAILED")
}

// The online check-in is meant to answer within 50 ms at the server. This
// scans 200 tickets from 10 doors at once and reports what it took.
func TestCheckInIsFast(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	n := tonight(t, a, host, nil)
	var barcodes []string
	for i := 0; i < 20; i++ {
		fan := a.SignUp(fmt.Sprintf("Fan %d", i))
		for _, tk := range buy(t, a, fan, n, 10) {
			barcodes = append(barcodes, tk.barcode)
		}
	}
	durations := make([]time.Duration, len(barcodes))
	done := make(chan int)
	for door := 0; door < 10; door++ {
		go func(door int) {
			for i := door; i < len(barcodes); i += 10 {
				start := time.Now()
				r := scan(a, host, n, map[string]any{"barcode": barcodes[i]})
				durations[i] = time.Since(start)
				if r.Status != 200 || r.Data["admitted"] != true {
					t.Errorf("scan %d: %d %v", i, r.Status, r.Data)
				}
			}
			done <- door
		}(door)
	}
	for range 10 {
		<-done
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p50, p99 := durations[len(durations)/2], durations[len(durations)*99/100]
	t.Logf("200 check-ins from 10 doors at once: p50 %v, p99 %v, slowest %v", p50, p99, durations[len(durations)-1])
	if p99 > 50*time.Millisecond && !raceDetector {
		t.Fatalf("check-in p99 %v is over 50 ms", p99)
	}
}

func TestADoorOnlyChecksInItsOwnEvent(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	mallory := a.SignUp("Mallory")
	victim := tonight(t, a, host, nil)
	tickets := buy(t, a, fan, victim, 1)
	own := tonight(t, a, mallory, nil)
	phone := a.Call("POST", "/events/"+own.eventID+"/check-in/devices", mallory.Access, map[string]any{"name": "Gate"}).Expect(t, 201, "").Data["device"].(map[string]any)["id"].(string)

	// Uploading another event's barcodes through your own event's phone admits nobody.
	a.Call("POST", "/events/"+own.eventID+"/dates/"+victim.dateID+"/check-ins", mallory.Access, map[string]any{"deviceId": phone, "scans": []map[string]any{
		{"clientScanId": "s1", "barcode": tickets[0].barcode, "scannedAt": iso(time.Now().Add(-time.Minute))},
	}}).Expect(t, 200, "")
	// Typed codes from another event read as unknown, not "not yours".
	if r := scan(a, mallory, own, map[string]any{"code": tickets[0].code}).Expect(t, 200, ""); r.Data["reason"] != "unknown_ticket" {
		t.Fatalf("typed code at another door: %v", r.Data)
	}
	if in := scan(a, host, victim, map[string]any{"barcode": tickets[0].barcode}).Expect(t, 200, ""); in.Data["admitted"] != true {
		t.Fatalf("the real holder was turned away: %v", in.Data)
	}
}

func TestTheDoorChecksTheHolderIsAtTheVenue(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Ada Obi")
	stranger := a.SignUp("Stranger")
	n := tonight(t, a, host, map[string]any{"geofenceRadiusM": 150})
	tickets := buy(t, a, fan, n, 3)
	where := func(tk ticket, who testapp.SignedIn, lat, lng float64) testapp.Response {
		return a.Call("PUT", "/tickets/"+tk.id+"/location", who.Access, map[string]any{"latitude": lat, "longitude": lng, "accuracyM": 20})
	}

	// Only the holder can say where their ticket is.
	where(tickets[0], stranger, 6.45, 3.39).Expect(t, 404, "NOT_FOUND")
	where(tickets[0], fan, 0, 0).Expect(t, 400, "VALIDATION_FAILED")

	// At the venue: in.
	where(tickets[0], fan, 6.4501, 3.3901).Expect(t, 200, "")
	if in := scan(a, host, n, map[string]any{"barcode": tickets[0].barcode}).Expect(t, 200, ""); in.Data["admitted"] != true {
		t.Fatalf("at the venue: %v", in.Data)
	}

	// Across town: kept out, and told how far.
	where(tickets[1], fan, 6.60, 3.35).Expect(t, 200, "")
	away := scan(a, host, n, map[string]any{"barcode": tickets[1].barcode}).Expect(t, 200, "")
	if away.Data["admitted"] != false || away.Data["reason"] != "away" || away.Data["distanceM"].(float64) < 10000 {
		t.Fatalf("away: %v", away.Data)
	}
	// Staff who can see them at the door can let them in anyway.
	if in := scan(a, host, n, map[string]any{"barcode": tickets[1].barcode, "override": true}).Expect(t, 200, ""); in.Data["admitted"] != true {
		t.Fatalf("override: %v", in.Data)
	}

	// No location from the phone: no venue check.
	if in := scan(a, host, n, map[string]any{"code": tickets[2].code}).Expect(t, 200, ""); in.Data["admitted"] != true {
		t.Fatalf("no location: %v", in.Data)
	}
}
