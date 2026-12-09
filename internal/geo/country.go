// Package geo works out where an event is from its coordinates.
package geo

// A country's rough rectangle. These are not borders: a point near a shared
// border (Togo and Ghana, Niger and Nigeria) can land in the wrong one. Good
// enough for a discovery filter, never for anything legal or financial. The
// list covers Africa and the diaspora hubs Vera sees events in; anywhere
// else is "Other" rather than a guess. Carried over from the first backend.
type box struct {
	name                           string
	minLat, maxLat, minLng, maxLng float64
}

// Listed in priority order: where rectangles overlap, the first match wins.
var countries = []box{
	{"Nigeria", 4.0, 14.0, 2.6, 14.7},
	{"Ghana", 4.5, 11.2, -3.3, 1.3},
	{"Benin", 6.2, 12.4, 0.7, 3.9},
	{"Togo", 6.0, 11.2, -0.2, 1.8},
	{"Ivory Coast", 4.3, 10.8, -8.6, -2.5},
	{"Liberia", 4.3, 8.6, -11.5, -7.4},
	{"Sierra Leone", 6.9, 10.0, -13.3, -10.3},
	{"Guinea", 7.2, 12.7, -15.1, -7.6},
	{"Guinea-Bissau", 10.9, 12.7, -16.8, -13.6},
	{"Senegal", 12.3, 16.7, -17.6, -11.3},
	{"Gambia", 13.0, 13.9, -16.9, -13.8},
	{"Mali", 10.1, 25.0, -12.3, 4.3},
	{"Burkina Faso", 9.4, 15.1, -5.6, 2.4},
	{"Niger", 11.6, 23.6, 0.1, 16.0},
	{"Cameroon", 1.6, 13.1, 8.4, 16.2},
	{"Chad", 7.4, 23.5, 13.4, 24.0},
	{"Central African Republic", 2.2, 11.0, 14.4, 27.5},
	{"Equatorial Guinea", 0.9, 2.3, 9.3, 11.4},
	{"Gabon", -3.9, 2.3, 8.7, 14.5},
	{"Republic of the Congo", -5.0, 3.7, 11.1, 18.6},
	{"DR Congo", -13.5, 5.4, 12.2, 31.3},
	{"Angola", -18.0, -4.4, 11.7, 24.1},
	{"Zambia", -18.1, -8.2, 21.9, 33.7},
	{"Malawi", -17.2, -9.4, 32.7, 35.9},
	{"Mozambique", -26.9, -10.5, 30.2, 40.8},
	{"Zimbabwe", -22.4, -15.6, 25.2, 33.1},
	{"Botswana", -26.9, -17.8, 19.9, 29.4},
	{"Namibia", -28.9, -16.9, 11.7, 25.3},
	{"South Africa", -34.9, -22.1, 16.5, 32.9},
	{"Lesotho", -30.7, -28.6, 27.0, 29.5},
	{"Eswatini", -27.3, -25.7, 30.8, 32.1},
	{"Kenya", -4.7, 5.5, 33.9, 41.9},
	{"Uganda", -1.5, 4.2, 29.6, 35.0},
	{"Tanzania", -11.8, -0.9, 29.3, 40.5},
	{"Rwanda", -2.9, -1.0, 28.9, 30.9},
	{"Burundi", -4.5, -2.3, 29.0, 30.9},
	{"Ethiopia", 3.4, 14.9, 33.0, 48.0},
	{"South Sudan", 3.5, 12.3, 24.1, 35.9},
	{"Sudan", 8.6, 22.2, 21.8, 38.6},
	{"Somalia", -1.7, 12.0, 40.9, 51.4},
	{"Djibouti", 10.9, 12.7, 41.7, 43.4},
	{"Eritrea", 12.4, 18.0, 36.4, 43.1},
	{"Egypt", 22.0, 31.7, 24.7, 36.9},
	{"Libya", 19.5, 33.2, 9.3, 25.2},
	{"Tunisia", 30.2, 37.6, 7.5, 11.6},
	{"Algeria", 18.9, 37.1, -8.7, 12.0},
	{"Morocco", 27.6, 35.9, -13.2, -1.0},
	{"Mauritania", 14.7, 27.3, -17.1, -4.8},
	{"Cape Verde", 14.8, 17.2, -25.4, -22.7},
	{"Madagascar", -25.6, -11.9, 43.2, 50.5},
	{"Mauritius", -20.6, -19.9, 57.3, 57.8},
	{"Seychelles", -5.7, -3.7, 55.1, 56.3},
	{"Comoros", -12.5, -11.4, 43.1, 44.6},
	{"United Kingdom", 49.8, 60.9, -8.6, 1.8},
	{"United States", 24.5, 49.4, -125.0, -66.9},
	{"Canada", 41.7, 83.1, -141.0, -52.6},
	{"United Arab Emirates", 22.5, 26.1, 51.0, 56.4},
}

// Country names the country a point falls in, or "Other".
func Country(latitude, longitude float64) string {
	for _, c := range countries {
		if latitude >= c.minLat && latitude <= c.maxLat && longitude >= c.minLng && longitude <= c.maxLng {
			return c.name
		}
	}
	return "Other"
}
