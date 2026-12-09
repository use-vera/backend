package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Weather gives a few words on rain over the next hours ("Dry till 11pm")
// from Open-Meteo, which is free and needs no key. It's a nicety: any
// failure means no weather, and the reply goes on without it.
type Weather struct {
	baseURL string
	client  *http.Client

	mu    sync.Mutex
	cache map[string]cachedOutlook
}

type cachedOutlook struct {
	hours []hourChance
	until time.Time
}

type hourChance struct {
	at     time.Time
	chance float64
}

const (
	weatherCacheFor = 30 * time.Minute
	weatherTimeout  = 3 * time.Second
	rainLikely      = 50
	weatherAhead    = 12
	// Places remembered at once; past this the cache starts over.
	weatherCacheSize = 2000
)

// NewWeather returns nil when baseURL is empty: no weather at all.
func NewWeather(baseURL string) *Weather {
	if baseURL == "" {
		return nil
	}
	return &Weather{baseURL: strings.TrimRight(baseURL, "/"), client: &http.Client{Timeout: weatherTimeout}, cache: map[string]cachedOutlook{}}
}

// Outlook is "Rain likely now", "Rain likely from 9pm", "Dry till 11pm" or
// "Dry for the next 12 hours", in the person's zone; "" when unknown.
func (w *Weather) Outlook(ctx context.Context, lat, lng float64, now time.Time, zone *time.Location) string {
	if w == nil {
		return ""
	}
	hours := w.hours(ctx, lat, lng, now)
	var upcoming []hourChance
	for _, h := range hours {
		if !h.at.Add(time.Hour).After(now) {
			continue
		}
		upcoming = append(upcoming, h)
		if len(upcoming) == weatherAhead {
			break
		}
	}
	if len(upcoming) == 0 {
		return ""
	}
	for i, h := range upcoming {
		if h.chance >= rainLikely {
			if i == 0 {
				return "Rain likely now"
			}
			return "Rain likely from " + clock(h.at, zone)
		}
	}
	return "Dry till " + clock(upcoming[len(upcoming)-1].at.Add(time.Hour), zone)
}

func clock(at time.Time, zone *time.Location) string {
	return strings.ToLower(at.In(zone).Format("3pm"))
}

// hours reads the hourly chance of rain near a point, cached for a while
// per ~1 km square so a busy evening makes few calls.
func (w *Weather) hours(ctx context.Context, lat, lng float64, now time.Time) []hourChance {
	key := fmt.Sprintf("%.2f,%.2f", lat, lng)
	w.mu.Lock()
	if cached, ok := w.cache[key]; ok && now.Before(cached.until) {
		w.mu.Unlock()
		return cached.hours
	}
	w.mu.Unlock()

	query := url.Values{
		"latitude": {fmt.Sprintf("%.2f", lat)}, "longitude": {fmt.Sprintf("%.2f", lng)},
		"hourly": {"precipitation_probability"}, "timezone": {"UTC"}, "forecast_days": {"2"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.baseURL+"/v1/forecast?"+query.Encode(), nil)
	if err != nil {
		return nil
	}
	res, err := w.client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	var body struct {
		Hourly struct {
			Time   []string   `json:"time"`
			Chance []*float64 `json:"precipitation_probability"`
		} `json:"hourly"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return nil
	}
	var hours []hourChance
	for i, raw := range body.Hourly.Time {
		at, err := time.Parse("2006-01-02T15:04", raw)
		if err != nil || i >= len(body.Hourly.Chance) || body.Hourly.Chance[i] == nil || math.IsNaN(*body.Hourly.Chance[i]) {
			continue
		}
		hours = append(hours, hourChance{at: at.UTC(), chance: *body.Hourly.Chance[i]})
	}
	w.mu.Lock()
	if len(w.cache) >= weatherCacheSize {
		w.cache = map[string]cachedOutlook{}
	}
	w.cache[key] = cachedOutlook{hours: hours, until: now.Add(weatherCacheFor)}
	w.mu.Unlock()
	return hours
}
