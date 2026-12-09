package geo

import "testing"

func TestCountry(t *testing.T) {
	for _, c := range []struct {
		lat, lng float64
		want     string
	}{
		{6.5244, 3.3792, "Nigeria"}, // Lagos
		{5.6037, -0.1870, "Ghana"},  // Accra
		{51.5072, -0.1276, "United Kingdom"},
		{-33.9249, 18.4241, "South Africa"},
		{48.8566, 2.3522, "Other"}, // Paris isn't listed
	} {
		if got := Country(c.lat, c.lng); got != c.want {
			t.Errorf("Country(%v, %v) = %q, want %q", c.lat, c.lng, got, c.want)
		}
	}
}
