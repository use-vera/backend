package safety

import (
	"math"
	"time"
)

// The confidence engine, carried over from v1 unchanged in its maths. It
// takes plain reports and returns plain numbers: no database, no auth, no
// notifications, so it can be tuned or replaced on its own.
//
// Confidence is never a fixed report count. It blends five signals over the
// reports on one emergency:
//   - count: a saturating curve of how many people, recency-weighted
//   - rate: new reports a minute over the last five (a spike means more)
//   - uniqueness: different people per report
//   - clustering: how tightly the reports' locations group
//   - agreement: how much the most-reported category dominates
//
// Each report counts less as it ages (half-life about ten minutes), so a
// score falls when reports stop coming. Re-sending refreshes a report's
// weight without counting as a new one for the rate.

const (
	recencyHalfLifeMinutes = 10.0
	rateWindow             = 5 * time.Minute
	clusterTightM          = 30.0
	clusterLooseM          = 300.0
	earthRadiusM           = 6378100.0
)

// severity weighs the categories where minutes matter most more heavily.
var severity = map[string]float64{
	"fire": 1.4, "structural_collapse": 1.4, "crowd_crush": 1.4, "violence": 1.4,
	"medical": 1.2, "security_threat": 1.2,
	"weather": 1, "other": 1,
}

type report struct {
	UserID    string    `json:"userId"`
	Category  string    `json:"category"`
	Latitude  float64   `json:"latitude"`
	Longitude float64   `json:"longitude"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type point struct{ lat, lng float64 }

type confidence struct {
	score          int
	reportsPerMin  float64
	uniqueReporter int
	centroid       *point
	category       string
}

func clamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }

// saturate is 0 at 0 and approaches 100 as x grows; scale sets how fast.
func saturate(x, scale float64) float64 { return 100 * (1 - math.Exp(-x/scale)) }

func haversine(a, b point) float64 {
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat, dLng := rad(b.lat-a.lat), rad(b.lng-a.lng)
	h := math.Pow(math.Sin(dLat/2), 2) + math.Cos(rad(a.lat))*math.Cos(rad(b.lat))*math.Pow(math.Sin(dLng/2), 2)
	return 2 * earthRadiusM * math.Asin(math.Sqrt(h))
}

func score(reports []report, now time.Time) confidence {
	if len(reports) == 0 {
		return confidence{}
	}
	weights := make([]float64, len(reports))
	users := map[string]bool{}
	for i, r := range reports {
		age := math.Max(0, now.Sub(r.UpdatedAt).Minutes())
		weight := severity[r.Category]
		if weight == 0 {
			weight = 1
		}
		weights[i] = math.Exp(-age/recencyHalfLifeMinutes) * weight
		users[r.UserID] = true
	}
	unique := len(users)

	total := 0.0
	for _, w := range weights {
		total += w
	}
	weightedUnique := total / math.Max(1, float64(len(reports))/math.Max(1, float64(unique)))
	countScore := saturate(weightedUnique, 3)

	recent := 0
	for _, r := range reports {
		if !r.CreatedAt.Before(now.Add(-rateWindow)) {
			recent++
		}
	}
	perMinute := float64(recent) / rateWindow.Minutes()
	rateScore := saturate(perMinute, 3)

	uniquenessScore := clamp(float64(unique)/float64(len(reports))*100, 0, 100)

	var centroid *point
	if total > 0 {
		c := point{}
		for i, r := range reports {
			c.lat += r.Latitude * weights[i]
			c.lng += r.Longitude * weights[i]
		}
		c.lat /= total
		c.lng /= total
		centroid = &c
	}

	// One report has no spread to measure: neutral.
	clusterScore := 50.0
	if centroid != nil && len(reports) > 1 {
		spread := 0.0
		for i, r := range reports {
			spread += haversine(point{r.Latitude, r.Longitude}, *centroid) * weights[i]
		}
		spread /= total
		switch {
		case spread <= clusterTightM:
			clusterScore = 100
		case spread >= clusterLooseM:
			clusterScore = 0
		default:
			clusterScore = 100 * (1 - (spread-clusterTightM)/(clusterLooseM-clusterTightM))
		}
	}

	byCategory := map[string]float64{}
	for i, r := range reports {
		byCategory[r.Category] += weights[i]
	}
	modal, modalWeight := "", -1.0
	for _, category := range categories { // fixed order, so ties settle the same way every time
		if w, ok := byCategory[category]; ok && w > modalWeight {
			modal, modalWeight = category, w
		}
	}
	agreementScore := 0.0
	if total > 0 {
		agreementScore = clamp(modalWeight/total*100, 0, 100)
	}

	raw := countScore*0.2 + rateScore*0.25 + uniquenessScore*0.15 + clusterScore*0.2 + agreementScore*0.2
	return confidence{
		score:          int(clamp(math.Round(raw), 0, 100)),
		reportsPerMin:  math.Round(perMinute*100) / 100,
		uniqueReporter: unique,
		centroid:       centroid,
		category:       modal,
	}
}
