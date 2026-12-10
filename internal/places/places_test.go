package places

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func fakeOSM(t *testing.T, calls *atomic.Int32, agent *atomic.Value) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		agent.Store(r.Header.Get("User-Agent"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search":
			if r.URL.Query().Get("format") != "jsonv2" || r.URL.Query().Get("countrycodes") != "ng" {
				t.Errorf("search query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`[{"lat":"6.4281","lon":"3.4219","name":"Terra Kulture","display_name":"Terra Kulture, Tiamiyu Savage, Victoria Island, Lagos State, Nigeria",
				"address":{"road":"Tiamiyu Savage","city":"Lagos","state":"Lagos State","country":"Nigeria"}},{"lat":"oops","lon":"1"}]`))
		case "/reverse":
			_, _ = w.Write([]byte(`{"lat":"6.5","lon":"3.4","display_name":"Somewhere","address":{"road":"Allen Avenue","town":"Ikeja","state":"Lagos State","country":"Nigeria"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestSearchAndReverse(t *testing.T) {
	var calls atomic.Int32
	var agent atomic.Value
	service := NewService(fakeOSM(t, &calls, &agent).URL, "VeraTest/1.0")
	ctx := context.Background()

	places, err := service.Search(ctx, "terra kulture", "NG")
	if err != nil {
		t.Fatal(err)
	}
	if len(places) != 1 || places[0].Name != "Terra Kulture" || places[0].State != "Lagos" || places[0].City != "Lagos" {
		t.Fatalf("places: %+v", places)
	}
	if agent.Load() != "VeraTest/1.0" {
		t.Fatalf("user agent %v", agent.Load())
	}
	// The same search again is answered from the cache.
	if _, err := service.Search(ctx, "terra kulture", "ng"); err != nil || calls.Load() != 1 {
		t.Fatalf("cached search made %d calls (%v)", calls.Load(), err)
	}

	start := time.Now()
	place, err := service.Reverse(ctx, 6.5, 3.4)
	if err != nil || place == nil || place.Name != "Allen Avenue, Ikeja" || place.City != "Ikeja" {
		t.Fatalf("reverse: %+v (%v)", place, err)
	}
	// Calls to OSM are at least a second apart.
	if time.Since(start) < 900*time.Millisecond {
		t.Fatalf("second call after %v", time.Since(start))
	}
}

func TestSearchChecksInput(t *testing.T) {
	service := NewService("http://127.0.0.1:1", "VeraTest/1.0")
	ctx := context.Background()
	for _, c := range []struct{ query, country string }{{"a", ""}, {"lagos", "nigeria"}, {"lagos", "ng;rm"}} {
		if _, err := service.Search(ctx, c.query, c.country); err == nil {
			t.Errorf("Search(%q, %q) should be refused", c.query, c.country)
		}
	}
	if _, err := service.Reverse(ctx, 91, 0); err == nil {
		t.Error("a point off the map should be refused")
	}
	// OSM unreachable: a clean "unavailable", not a crash or a leak of the error.
	if _, err := service.Search(ctx, "lagos", ""); err != errUnavailable {
		t.Errorf("unreachable: %v", err)
	}
}
