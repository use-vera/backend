//go:build integration

package safety_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

type night struct{ eventID, dateID, tierID string }

// tonight is an event whose doors are open now: it started an hour ago.
func tonight(t *testing.T, a *testapp.App, host testapp.SignedIn) night {
	t.Helper()
	start := time.Now().Add(-time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Tonight", "address": "1 Door Street", "latitude": 6.45, "longitude": 3.39,
		"startsAt": iso(start), "endsAt": iso(start.Add(6 * time.Hour)), "publish": true,
		"tiers": []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 500}},
	}).Expect(t, 201, "")
	return night{
		eventID: created.Data["event"].(map[string]any)["id"].(string),
		dateID:  created.Data["date"].(map[string]any)["id"].(string),
		tierID:  created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string),
	}
}

// arrive gets someone a free ticket and, when scanned, checks them in.
func arrive(t *testing.T, a *testapp.App, n night, door, fan testapp.SignedIn, scanned bool) {
	t.Helper()
	a.Call("POST", "/events/"+n.eventID+"/checkout", fan.Access, map[string]any{"dateId": n.dateID, "tierId": n.tierID}).Expect(t, 201, "")
	if !scanned {
		return
	}
	for _, d := range a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "").Data["dates"].([]any) {
		for _, k := range d.(map[string]any)["tickets"].([]any) {
			code := k.(map[string]any)["code"].(string)
			a.Call("POST", "/events/"+n.eventID+"/dates/"+n.dateID+"/check-in", door.Access, map[string]any{"code": code}).Expect(t, 200, "")
		}
	}
}

// fire is a report from just inside the venue.
func fire(category string, offset float64) map[string]any {
	return map[string]any{"category": category, "description": "Smoke by the bar", "latitude": 6.45 + offset, "longitude": 3.39, "accuracyM": 10}
}

func kinds(t *testing.T, a *testapp.App, who testapp.SignedIn) []string {
	t.Helper()
	var out []string
	for _, item := range a.Call("GET", "/me/notifications", who.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
		out = append(out, item.(map[string]any)["kind"].(string))
	}
	return out
}

func TestReportingAnEmergency(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	door := a.SignUp("Door")
	ada, bayo, chidi, dayo := a.SignUp("Ada"), a.SignUp("Bayo"), a.SignUp("Chidi"), a.SignUp("Dayo")
	late := a.SignUp("Late")
	stranger := a.SignUp("Stranger")
	n := tonight(t, a, host)
	a.Call("POST", "/events/"+n.eventID+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")
	for _, fan := range []testapp.SignedIn{ada, bayo, chidi, dayo} {
		arrive(t, a, n, door, fan, true)
	}
	arrive(t, a, n, door, late, false)
	reports := "/events/" + n.eventID + "/emergency-reports"

	// Only people inside, checked in, with a usable location.
	a.Call("POST", reports, late.Access, fire("fire", 0)).Expect(t, 409, "NOT_CHECKED_IN")
	a.Call("POST", reports, stranger.Access, fire("fire", 0)).Expect(t, 409, "NOT_CHECKED_IN")
	vague := fire("fire", 0)
	vague["accuracyM"] = 300
	a.Call("POST", reports, ada.Access, vague).Expect(t, 400, "LOCATION_TOO_VAGUE")
	a.Call("POST", reports, ada.Access, fire("fire", 0.05)).Expect(t, 409, "OUTSIDE_VENUE")
	a.Call("POST", reports, ada.Access, fire("alien_invasion", 0)).Expect(t, 400, "VALIDATION_FAILED")

	// One report: noticed by the host and staff, nobody alerted yet.
	first := a.Call("POST", reports, ada.Access, fire("fire", 0)).Expect(t, 201, "")
	if first.Queries > 8 {
		t.Fatalf("a report took %d queries", first.Queries)
	}
	emergencyID := first.Data["emergencyId"].(string)
	overview := a.Call("GET", "/events/"+n.eventID+"/safety", door.Access, nil).Expect(t, 200, "")
	listed := overview.Data["emergencies"].([]any)[0].(map[string]any)
	if overview.Data["isHost"] != false || listed["status"] != "detected" || listed["confidence"] != float64(54) || overview.Queries > 3 {
		t.Fatalf("after one report: %v (%d queries)", overview.Data, overview.Queries)
	}
	if a.SendAlerts() != 0 {
		t.Fatal("one report alerted the crowd")
	}
	a.Call("GET", "/events/"+n.eventID+"/safety", stranger.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")
	if alert := a.Call("GET", "/events/"+n.eventID+"/emergency", chidi.Access, nil).Expect(t, 200, "").Data["alert"]; alert != nil {
		t.Fatalf("the crowd saw it before the alert: %v", alert)
	}

	// Two people can cross the score, but an automatic alert needs three.
	if second := a.Call("POST", reports, bayo.Access, fire("fire", 0.0001)).Expect(t, 201, ""); second.Data["emergencyId"] != emergencyID {
		t.Fatalf("the second report started another emergency: %v", second.Data)
	}
	if a.SendAlerts() != 0 {
		t.Fatal("two people alerted the crowd")
	}
	// A third person nearby: everyone at the date is told, once.
	if third := a.Call("POST", reports, chidi.Access, fire("fire", 0)).Expect(t, 201, ""); third.Queries > 8 {
		t.Fatalf("the alerting report took %d queries", third.Queries)
	}
	if sent := a.SendAlerts(); sent != 1 {
		t.Fatalf("queued %d alerts", sent)
	}
	for _, who := range []testapp.SignedIn{ada, bayo, chidi, dayo, host, door} {
		if !slices.Contains(kinds(t, a, who), "emergency_alert") {
			t.Fatal("someone at the event wasn't alerted")
		}
	}
	for _, who := range []testapp.SignedIn{late, stranger} {
		if slices.Contains(kinds(t, a, who), "emergency_alert") {
			t.Fatal("someone not at the event was alerted")
		}
	}
	seen := a.Call("GET", "/events/"+n.eventID+"/emergency", chidi.Access, nil).Expect(t, 200, "").Data["alert"].(map[string]any)
	if seen["title"] != "Fire reported at Tonight" || seen["emergencyId"] != emergencyID {
		t.Fatalf("alert: %v", seen)
	}
	if a.Call("GET", "/events/"+n.eventID+"/emergency", stranger.Access, nil).Expect(t, 200, "").Data["alert"] != nil {
		t.Fatal("a stranger saw the alert")
	}

	// More reports don't alert again.
	a.Call("POST", reports, dayo.Access, fire("fire", 0)).Expect(t, 201, "")
	if a.SendAlerts() != 0 {
		t.Fatal("the crowd was alerted twice")
	}
	detail := a.Call("GET", "/events/"+n.eventID+"/emergencies/"+emergencyID, door.Access, nil).Expect(t, 200, "").Data
	broadcasts := detail["broadcasts"].([]any)
	if len(detail["reports"].([]any)) != 4 || detail["status"] != "alerted" || len(broadcasts) != 1 ||
		broadcasts[0].(map[string]any)["recipientCount"] != float64(6) {
		t.Fatalf("detail: %v", detail)
	}
	a.Call("GET", "/events/"+n.eventID+"/emergencies/"+emergencyID, ada.Access, nil).Expect(t, 404, "EMERGENCY_NOT_FOUND")

	// Door staff tell the crowd more; only the host changes the settings.
	a.Call("POST", "/events/"+n.eventID+"/emergencies/"+emergencyID+"/broadcasts", ada.Access, map[string]any{"message": "Run"}).Expect(t, 404, "EMERGENCY_NOT_FOUND")
	a.Call("POST", "/events/"+n.eventID+"/emergencies/"+emergencyID+"/broadcasts", door.Access, map[string]any{"message": "Use the north exit."}).Expect(t, 201, "")
	a.SendAlerts()
	if !slices.Contains(kinds(t, a, chidi), "emergency_update") {
		t.Fatal("the update didn't reach the crowd")
	}
	a.Call("PATCH", "/events/"+n.eventID+"/safety", door.Access, map[string]any{"threshold": 90}).Expect(t, 403, "HOST_ONLY")
	a.Call("PATCH", "/events/"+n.eventID+"/safety", host.Access, map[string]any{"threshold": 20}).Expect(t, 400, "VALIDATION_FAILED")
	if set := a.Call("PATCH", "/events/"+n.eventID+"/safety", host.Access, map[string]any{"threshold": 90}).Expect(t, 200, "").Data; set["threshold"] != float64(90) {
		t.Fatalf("settings: %v", set)
	}

	// Resolved as a false alarm, it's over for the crowd; a new report starts afresh.
	a.Call("POST", "/events/"+n.eventID+"/emergencies/"+emergencyID+"/resolve", door.Access, map[string]any{"falseAlarm": true, "note": "Smoke machine."}).Expect(t, 200, "")
	a.Call("POST", "/events/"+n.eventID+"/emergencies/"+emergencyID+"/resolve", door.Access, map[string]any{}).Expect(t, 404, "EMERGENCY_NOT_FOUND")
	if a.Call("GET", "/events/"+n.eventID+"/emergency", chidi.Access, nil).Expect(t, 200, "").Data["alert"] != nil {
		t.Fatal("a resolved emergency still shows")
	}
	if again := a.Call("POST", reports, ada.Access, fire("medical", 0)).Expect(t, 201, ""); again.Data["emergencyId"] == emergencyID {
		t.Fatal("a report joined a resolved emergency")
	}
	// After a false alarm, the same crowd reporting again can't set off another automatic alert.
	for _, who := range []testapp.SignedIn{bayo, chidi, dayo} {
		a.Call("POST", reports, who.Access, fire("medical", 0)).Expect(t, 201, "")
	}
	if a.SendAlerts() != 0 {
		t.Fatal("reports after a false alarm alerted the crowd again")
	}
}

func TestStaffAlertWhenAutomaticAlertsAreOff(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada, bayo, cleo := a.SignUp("Ada"), a.SignUp("Bayo"), a.SignUp("Cleo")
	n := tonight(t, a, host)
	for _, fan := range []testapp.SignedIn{ada, bayo, cleo} {
		arrive(t, a, n, host, fan, true)
	}
	reports := "/events/" + n.eventID + "/emergency-reports"
	a.Call("PATCH", "/events/"+n.eventID+"/safety", host.Access, map[string]any{"autoAlerts": false}).Expect(t, 200, "")

	id := a.Call("POST", reports, ada.Access, fire("crowd_crush", 0)).Expect(t, 201, "").Data["emergencyId"].(string)
	a.Call("POST", reports, bayo.Access, fire("crowd_crush", 0)).Expect(t, 201, "")
	a.Call("POST", reports, cleo.Access, fire("crowd_crush", 0)).Expect(t, 201, "")
	if a.SendAlerts() != 0 {
		t.Fatal("alerted with automatic alerts off")
	}
	a.Call("POST", "/events/"+n.eventID+"/emergencies/"+id+"/broadcasts", host.Access, map[string]any{"message": "Move back from the stage slowly."}).Expect(t, 201, "")
	a.SendAlerts()
	if !slices.Contains(kinds(t, a, ada), "emergency_alert") {
		t.Fatal("the host's first message should be the alert")
	}
	if alert := a.Call("GET", "/events/"+n.eventID+"/emergency", bayo.Access, nil).Expect(t, 200, "").Data["alert"].(map[string]any); alert["body"] != "Move back from the stage slowly." {
		t.Fatalf("alert: %v", alert)
	}

	a.Call("PATCH", "/events/"+n.eventID+"/safety", host.Access, map[string]any{"reportsEnabled": false}).Expect(t, 200, "")
	a.Call("POST", reports, ada.Access, fire("fire", 0)).Expect(t, 409, "REPORTING_OFF")
}

func TestEmergenciesCloseWhenTheDateEnds(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada := a.SignUp("Ada")
	n := tonight(t, a, host)
	arrive(t, a, n, host, ada, true)
	id := a.Call("POST", "/events/"+n.eventID+"/emergency-reports", ada.Access, fire("medical", 0)).Expect(t, 201, "").Data["emergencyId"].(string)

	if _, err := a.Pool.Exec(context.Background(), `UPDATE event_occurrences SET ends_at = now() - interval '1 minute' WHERE id = $1`, n.dateID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Safety.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status := a.Call("GET", "/events/"+n.eventID+"/emergencies/"+id, host.Access, nil).Expect(t, 200, "").Data["status"]; status != "resolved" {
		t.Fatalf("status after the date ended: %v", status)
	}
}
