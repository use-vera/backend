//go:build integration

package pages_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func createEvent(t *testing.T, a *testapp.App, host testapp.SignedIn, name string, publish bool) string {
	t.Helper()
	start := time.Now().Add(10 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": name, "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": iso(start), "endsAt": iso(start.Add(4 * time.Hour)),
		"tiers": []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 10}}, "publish": publish,
	}).Expect(t, 201, "")
	return created.Data["event"].(map[string]any)["id"].(string)
}

func unique(prefix string) string { return fmt.Sprintf("%s-%d", prefix, rand.IntN(1_000_000_000)) }

func TestBuildingAndPublishingAPage(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	mallory := a.SignUp("Mallory")
	name := unique("Afro Night")
	id := createEvent(t, a, host, name, true)

	editor := a.Call("GET", "/events/"+id+"/page", host.Access, nil).Expect(t, 200, "")
	if editor.Data["page"] != nil || len(editor.Data["starterBlocks"].([]any)) != 5 || editor.Data["suggestedSlug"] != strings.ReplaceAll(strings.ToLower(name), " ", "-") {
		t.Fatalf("editor before a page: %v", editor.Data)
	}
	a.Call("GET", "/events/"+id+"/page", mallory.Access, nil).Expect(t, 403, "FORBIDDEN")
	a.Call("PUT", "/events/"+id+"/page", mallory.Access, map[string]any{"slug": "mine"}).Expect(t, 403, "FORBIDDEN")

	slug := unique("afro-night")
	saved := a.Call("PUT", "/events/"+id+"/page", host.Access, map[string]any{
		"slug":  slug,
		"theme": map[string]any{"preset": "midnight", "accent": "#FF5A1F", "font": "serif"},
		"blocks": []map[string]any{
			{"id": "hero", "type": "hero", "props": map[string]any{"headline": "Afro Night", "imageUrl": "https://res.cloudinary.com/vera/image/upload/a.jpg"}},
			{"id": "lineup", "type": "lineup", "props": map[string]any{"heading": "Line-up", "items": []map[string]any{{"name": "Tems", "time": "11pm"}}}},
			{"id": "tickets", "type": "tickets", "props": map[string]any{"layout": "list", "showRemaining": false}},
			{"id": "footer", "type": "footer", "props": map[string]any{}},
		},
		"seo": map[string]any{"title": "Afro Night in Lagos"},
	}).Expect(t, 200, "")
	page := saved.Data["page"].(map[string]any)
	if page["slug"] != slug || page["status"] != "draft" || page["theme"].(map[string]any)["font"] != "classic" {
		t.Fatalf("saved page: %v", page)
	}

	// Not published: nobody else sees it; the organizer gets a preview.
	a.Call("GET", "/pages/"+slug, "", nil).Expect(t, 404, "PAGE_NOT_FOUND")
	if preview := a.Call("GET", "/pages/"+slug, host.Access, nil).Expect(t, 200, ""); preview.Data["preview"] != true {
		t.Fatal("the organizer should see a preview")
	}

	a.Call("POST", "/events/"+id+"/page/publish", host.Access, nil).Expect(t, 200, "")
	public := a.Call("GET", "/pages/"+slug, "", nil).Expect(t, 200, "")
	if public.Data["preview"] != false || len(public.Data["blocks"].([]any)) != 4 {
		t.Fatalf("public page: %v", public.Data)
	}
	if public.Data["event"].(map[string]any)["event"].(map[string]any)["id"] != id {
		t.Fatal("the page should carry its event")
	}
	if public.Queries > 2 {
		t.Fatalf("a public page took %d queries", public.Queries)
	}

	// A live page can't lose its tickets section.
	a.Call("PUT", "/events/"+id+"/page", host.Access, map[string]any{
		"blocks": []map[string]any{{"id": "footer", "type": "footer", "props": map[string]any{}}},
	}).Expect(t, 400, "BLOCKS_REQUIRED")

	// A new address; the old one still works and says where the page went.
	renamed := unique("afro-night-2027")
	a.Call("PUT", "/events/"+id+"/page", host.Access, map[string]any{"slug": renamed}).Expect(t, 200, "")
	old := a.Call("GET", "/pages/"+slug, "", nil).Expect(t, 200, "")
	if old.Data["redirected"] != true || old.Data["canonicalSlug"] != renamed {
		t.Fatalf("old address: %v %v", old.Data["redirected"], old.Data["canonicalSlug"])
	}

	// Nobody else can take either address.
	other := createEvent(t, a, host, unique("Other"), true)
	a.Call("PUT", "/events/"+other+"/page", host.Access, map[string]any{"slug": slug}).Expect(t, 409, "SLUG_TAKEN")
	check := a.Call("GET", "/events/"+other+"/page/slug?slug="+renamed, host.Access, nil).Expect(t, 200, "")
	if check.Data["available"] != false {
		t.Fatal("a taken address should not be available")
	}

	// Taking the page down hides it again.
	a.Call("POST", "/events/"+id+"/page/unpublish", host.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/pages/"+renamed, "", nil).Expect(t, 404, "PAGE_NOT_FOUND")
}

func TestPageContentIsChecked(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	id := createEvent(t, a, host, unique("Checks"), true)

	cases := map[string]map[string]any{
		"unknown block":  {"blocks": []map[string]any{{"id": "x", "type": "script", "props": map[string]any{}}}},
		"unknown field":  {"blocks": []map[string]any{{"id": "x", "type": "text", "props": map[string]any{"onload": "alert(1)"}}}},
		"image off Vera": {"blocks": []map[string]any{{"id": "x", "type": "hero", "props": map[string]any{"imageUrl": "https://evil.example/x.png"}}}},
		"script url":     {"blocks": []map[string]any{{"id": "x", "type": "hero", "props": map[string]any{"imageUrl": "javascript:alert(1)"}}}},
		"too long":       {"blocks": []map[string]any{{"id": "x", "type": "text", "props": map[string]any{"body": strings.Repeat("a", 5001)}}}},
		"wrong type":     {"blocks": []map[string]any{{"id": "x", "type": "venue", "props": map[string]any{"showMap": "yes"}}}},
		"same id twice": {"blocks": []map[string]any{
			{"id": "x", "type": "footer", "props": map[string]any{}}, {"id": "x", "type": "footer", "props": map[string]any{}}}},
		"too many items": {"blocks": []map[string]any{{"id": "x", "type": "faq", "props": map[string]any{
			"items": make([]map[string]any, 31)}}}},
		"reviews limit": {"blocks": []map[string]any{{"id": "x", "type": "reviews", "props": map[string]any{"limit": 50}}}},
		"bad accent":    {"theme": map[string]any{"accent": "red; background:url(x)"}},
		"bad seo image": {"seo": map[string]any{"imageUrl": "http://res.cloudinary.com/x.png"}},
		"reserved slug": {"slug": "events"},
		"short slug":    {"slug": "ab"},
	}
	for label, body := range cases {
		if got := a.Call("PUT", "/events/"+id+"/page", host.Access, body); got.Status != 400 && got.Status != 409 {
			t.Errorf("%s: got %d %s", label, got.Status, got.Code)
		}
	}
	// Junk in an address is tidied, not refused.
	check := a.Call("GET", "/events/"+id+"/page/slug?slug="+"My%20Big%20Night!!", host.Access, nil).Expect(t, 200, "")
	if check.Data["slug"] != "my-big-night" {
		t.Fatalf("slug: %v", check.Data["slug"])
	}
}

func TestADraftEventTakesItsPageDown(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	id := createEvent(t, a, host, unique("Draft"), false)
	slug := unique("draft-night")
	a.Call("PUT", "/events/"+id+"/page", host.Access, map[string]any{"slug": slug}).Expect(t, 200, "")
	a.Call("POST", "/events/"+id+"/page/publish", host.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/pages/"+slug, "", nil).Expect(t, 404, "PAGE_NOT_FOUND")
}
