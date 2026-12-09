// Command loadseed fills a local database with people, events and tickets
// for the k6 load test in loadtest/, through the running API where it can
// (so the data is made the way the app makes it) and straight into the
// database for what the API can't do without an inbox (signing people in).
//
// It refuses to run anywhere but development and test.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	mathrand "math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/config"
	"github.com/use-vera/backend/internal/db"
)

type person struct {
	UserID string `json:"userId"`
	Token  string `json:"token"`
}

type seed struct {
	Base    string   `json:"base"`
	Hosts   []person `json:"hosts"`
	Fans    []person `json:"fans"`
	Events  []string `json:"events"`
	Tonight struct {
		EventID string   `json:"eventId"`
		DateID  string   `json:"dateId"`
		Host    person   `json:"host"`
		Codes   []string `json:"codes"`
	} `json:"tonight"`
}

func main() {
	base := flag.String("base", "http://localhost:8080", "the running API")
	hosts := flag.Int("hosts", 10, "people who host events")
	fans := flag.Int("fans", 200, "people who go to them")
	out := flag.String("out", "bin/loadtest/seed.json", "where to write tokens and ids for k6")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if cfg.Env != config.Development && cfg.Env != config.Test {
		log.Fatalf("loadseed only runs in development or test, not %s", cfg.Env)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, db.Options{URL: cfg.DatabaseURL, MaxConns: 4, StatementTimeout: 10 * time.Second})
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	// An hour, so a run doesn't outlive its tokens.
	tokens := auth.NewTokens(cfg.AccessTokenKey, time.Hour)

	run := randomHex(4)
	signIn := func(name string, i int) person {
		var userID, sessionID string
		email := fmt.Sprintf("loadtest+%s-%s-%d@vera.invalid", run, name, i)
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, full_name, city, terms_accepted_at, last_sign_in_at)
			VALUES ($1, $2, 'Lagos', now(), now()) RETURNING id`, email, fmt.Sprintf("Load %s %d", name, i)).Scan(&userID); err != nil {
			log.Fatalf("creating a person: %v", err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO sessions (user_id, refresh_hash, device_name, platform, expires_at)
			VALUES ($1, $2, 'k6', 'unknown', now() + interval '1 day') RETURNING id`, userID, randomHex(32)).Scan(&sessionID); err != nil {
			log.Fatalf("creating a session: %v", err)
		}
		token, _, err := tokens.Issue(userID, sessionID)
		if err != nil {
			log.Fatal(err)
		}
		return person{UserID: userID, Token: token}
	}

	s := seed{Base: *base}
	for i := range *hosts {
		s.Hosts = append(s.Hosts, signIn("host", i))
	}
	for i := range *fans {
		s.Fans = append(s.Fans, signIn("fan", i))
	}
	api := client{base: *base}

	// Three events per host over the next fortnight, around Lagos Island.
	type created struct{ id, dateID, freeTier string }
	var events []created
	for h, host := range s.Hosts {
		for e := range 3 {
			start := time.Now().Add(time.Duration(24+h*7+e*30) * time.Hour).Truncate(time.Hour)
			body := map[string]any{
				"name": fmt.Sprintf("Load night %s %d-%d", run, h, e), "address": "1 Load Street", "city": "Lagos",
				"latitude": 6.45 + mathrand.Float64()*0.05, "longitude": 3.39 + mathrand.Float64()*0.05,
				"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(5 * time.Hour).UTC().Format(time.RFC3339),
				"publish": true, "description": "A night made for the load test.",
				"tiers": []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 2000}},
			}
			var out struct {
				Event struct{ ID string }   `json:"event"`
				Date  struct{ ID string }   `json:"date"`
				Tiers []struct{ ID string } `json:"tiers"`
			}
			api.call("POST", "/v2/events", host.Token, body, &out)
			events = append(events, created{out.Event.ID, out.Date.ID, out.Tiers[0].ID})
			s.Events = append(s.Events, out.Event.ID)
		}
	}

	// Each fan holds a free ticket to two events and follows a few people.
	for i, fan := range s.Fans {
		for _, k := range []int{i % len(events), (i*7 + 3) % len(events)} {
			e := events[k]
			api.call("POST", "/v2/events/"+e.id+"/checkout", fan.Token, map[string]any{"dateId": e.dateID, "tierId": e.freeTier}, nil)
		}
		for j := 1; j <= 3; j++ {
			other := s.Fans[(i+j*11)%len(s.Fans)]
			if other.UserID != fan.UserID {
				api.call("POST", "/v2/people/"+other.UserID+"/follow", fan.Token, nil, nil)
			}
		}
	}

	// Tonight's event, doors open, with many tickets to scan at once.
	host := s.Hosts[0]
	start := time.Now().Add(-time.Hour).Truncate(time.Minute)
	var tonight struct {
		Event struct{ ID string }   `json:"event"`
		Date  struct{ ID string }   `json:"date"`
		Tiers []struct{ ID string } `json:"tiers"`
	}
	api.call("POST", "/v2/events", host.Token, map[string]any{
		"name": "Load door " + run, "address": "2 Door Street", "city": "Lagos", "latitude": 6.44, "longitude": 3.42,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(6 * time.Hour).UTC().Format(time.RFC3339), "publish": true,
		"tiers": []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 5000}},
	}, &tonight)
	s.Tonight.EventID, s.Tonight.DateID, s.Tonight.Host = tonight.Event.ID, tonight.Date.ID, host
	for _, fan := range s.Fans {
		api.call("POST", "/v2/events/"+tonight.Event.ID+"/checkout", fan.Token,
			map[string]any{"dateId": tonight.Date.ID, "tierId": tonight.Tiers[0].ID, "quantity": 10}, nil)
		var wallet struct {
			Dates []struct {
				DateID  string `json:"dateId"`
				Tickets []struct {
					Code string `json:"code"`
				} `json:"tickets"`
			} `json:"dates"`
		}
		api.call("GET", "/v2/me/tickets", fan.Token, nil, &wallet)
		for _, d := range wallet.Dates {
			if d.DateID == tonight.Date.ID {
				for _, k := range d.Tickets {
					s.Tonight.Codes = append(s.Tonight.Codes, k.Code)
				}
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(*out), 0o700); err != nil {
		log.Fatal(err)
	}
	encoded, _ := json.MarshalIndent(s, "", "  ")
	// Tokens: readable only by you.
	if err := os.WriteFile(*out, encoded, 0o600); err != nil {
		log.Fatal(err)
	}
	log.Printf("seeded %d hosts, %d fans, %d events, %d door tickets into %s", len(s.Hosts), len(s.Fans), len(s.Events), len(s.Tonight.Codes), *out)
}

type client struct{ base string }

// call fails the seed on anything but success: a half-made data set would
// make the load numbers meaningless.
func (c client) call(method, path, token string, body, out any) {
	var reader io.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		log.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		log.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode >= 300 {
		log.Fatalf("%s %s: %d %s", method, path, response.StatusCode, raw)
	}
	if out != nil {
		var envelope struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Data) > 0 {
			raw = envelope.Data
		}
		if err := json.Unmarshal(raw, out); err != nil {
			log.Fatalf("%s %s: reading the answer: %v", method, path, err)
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		log.Fatal(err)
	}
	return hex.EncodeToString(b)
}
