package safety

import (
	"testing"
	"time"
)

func TestConfidence(t *testing.T) {
	now := time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC)
	at := func(user, category string, lat float64, ago time.Duration) report {
		return report{UserID: user, Category: category, Latitude: lat, Longitude: 3.39, CreatedAt: now.Add(-ago), UpdatedAt: now.Add(-ago)}
	}
	if got := score(nil, now); got.score != 0 || got.centroid != nil {
		t.Fatalf("no reports: %+v", got)
	}
	one := score([]report{at("a", "fire", 6.45, 0)}, now)
	two := score([]report{at("a", "fire", 6.45, 0), at("b", "fire", 6.4501, 0)}, now)
	if one.score != 54 || two.score != 70 || two.category != "fire" || two.uniqueReporter != 2 {
		t.Fatalf("one %+v, two %+v", one, two)
	}
	// Reports far apart, or about different things, are less convincing.
	apart := score([]report{at("a", "fire", 6.45, 0), at("b", "fire", 6.46, 0)}, now)
	mixed := score([]report{at("a", "fire", 6.45, 0), at("b", "weather", 6.4501, 0)}, now)
	if apart.score >= two.score || mixed.score >= two.score {
		t.Fatalf("apart %d, mixed %d, close and agreeing %d", apart.score, mixed.score, two.score)
	}
	// And they fade, though only count and rate do: the same two reports half
	// an hour on drop below the alert line but stay detected (as in v1).
	if old := score([]report{at("a", "fire", 6.45, 30*time.Minute), at("b", "fire", 6.4501, 30*time.Minute)}, now); old.score >= 70 || old.score < 35 {
		t.Fatalf("old reports scored %d", old.score)
	}
}
