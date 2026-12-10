//go:build integration

package events_test

import (
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func at(days float64) string {
	return time.Now().Add(time.Duration(days * 24 * float64(time.Hour))).UTC().Format(time.RFC3339)
}

func TestPresaleTiers(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")

	withTiers := func(tiers []map[string]any) map[string]any {
		body := newEvent()
		body["tiers"] = tiers
		body["publish"] = true
		return body
	}

	// A presale needs its own window.
	a.Call("POST", "/events", host.Access, withTiers([]map[string]any{
		{"name": "Early", "priceKobo": 400000, "quantity": 30, "presale": true},
		{"name": "Regular", "priceKobo": 500000, "quantity": 200},
	})).Expect(t, 400, "VALIDATION_FAILED")
	// Main sales can't open before the presale ends.
	a.Call("POST", "/events", host.Access, withTiers([]map[string]any{
		{"name": "Early", "priceKobo": 400000, "quantity": 30, "presale": true, "availableFrom": at(1), "availableUntil": at(3)},
		{"name": "Regular", "priceKobo": 500000, "quantity": 200, "availableFrom": at(2)},
	})).Expect(t, 400, "VALIDATION_FAILED")
	// The presale ends before the event starts (it starts in 10 days).
	a.Call("POST", "/events", host.Access, withTiers([]map[string]any{
		{"name": "Early", "priceKobo": 400000, "quantity": 30, "presale": true, "availableFrom": at(1), "availableUntil": at(11)},
		{"name": "Regular", "priceKobo": 500000, "quantity": 200},
	})).Expect(t, 400, "VALIDATION_FAILED")
	// Not presale alone.
	a.Call("POST", "/events", host.Access, withTiers([]map[string]any{
		{"name": "Early", "priceKobo": 400000, "quantity": 30, "presale": true, "availableFrom": at(1), "availableUntil": at(3)},
	})).Expect(t, 400, "VALIDATION_FAILED")

	created := a.Call("POST", "/events", host.Access, withTiers([]map[string]any{
		{"name": "Early", "priceKobo": 400000, "quantity": 30, "presale": true, "availableFrom": at(-1), "availableUntil": at(3)},
		{"name": "Regular", "priceKobo": 500000, "quantity": 200, "availableFrom": at(3)},
	})).Expect(t, 201, "")
	tiers := created.Data["tiers"].([]any)
	early, regular := tiers[0].(map[string]any), tiers[1].(map[string]any)
	if early["presale"] != true || early["state"] != "on_sale" || regular["presale"] != false || regular["state"] != "not_yet" {
		t.Fatalf("tiers: %v", tiers)
	}
}

func TestVenueSuggestions(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	body := newEvent()
	body["venueName"] = "Zylophone Hall Ikoyi"
	a.Call("POST", "/events", host.Access, body).Expect(t, 201, "")

	found := a.Call("GET", "/venues/search?q=zylophone&lat=6.43&lng=3.42", host.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(found) == 0 || found[0].(map[string]any)["name"] != "Zylophone Hall Ikoyi" {
		t.Fatalf("venues: %v", found)
	}
	if none := a.Call("GET", "/venues/search?q=z", host.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(none) != 0 {
		t.Fatalf("one letter matched: %v", none)
	}
	a.Call("GET", "/venues/search?q=hall&lat=6.4", host.Access, nil).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("GET", "/venues/search?q=hall", "", nil).Expect(t, 401, "UNAUTHORIZED")
}
