package main

// The demo's people, places and events. Every name here is made up; places
// are real neighbourhoods with made-up venues, except public spaces.

type demoPerson struct {
	name, handle, bio, city string
}

var demoHosts = []demoPerson{
	{"Tolu Adebayo", "toluadebayo", "I throw the rooftop parties your group chat talks about. Island sounds, good people.", "Lagos"},
	{"Chiamaka Eze", "chiamakaeze", "Curator. Art, poetry and long conversations in Yaba.", "Lagos"},
	{"Seun Ogunleye", "seunlaughs", "Stand-up comic and host of Stand-Up Saturdays.", "Lagos"},
	{"Ifeoma Nwosu", "ifeomaeats", "Food markets, supper clubs and anything with pepper.", "Lagos"},
	{"Kunle Bello", "kunlebello", "Runs, rides and five-a-side. Lagos moves at sunrise.", "Lagos"},
	{"Zainab Musa", "zainabmusa", "Community events in Abuja. Bring a friend.", "Abuja"},
	{"Emeka Okafor", "emekabuilds", "Founder, meetup organiser, coffee enthusiast.", "Lagos"},
	{"Adaeze Ike", "adaezeike", "Wellness coach. Yoga on the beach, breathwork in the city.", "Lagos"},
	{"Damilola Fashola", "damifash", "Thrift, Ankara and the people who wear it best.", "Lagos"},
	{"Babatunde Olaniyan", "tundeplays", "Saxophone, highlife and Sunday jazz.", "Ibadan"},
	{"Nneka Amadi", "nnekaamadi", "Events in Port Harcourt. Garden City, good times.", "Port Harcourt"},
	{"Femi Lawal", "femilawal", "Film nights, screenings and the odd Q&A.", "Lagos"},
}

var demoFans = []demoPerson{
	{"Aisha Bello", "aishab", "", "Lagos"}, {"David Okon", "davidokon", "", "Lagos"}, {"Funmi Ajayi", "funmiajayi", "", "Lagos"},
	{"Obinna Chukwu", "obinnac", "", "Lagos"}, {"Halima Yusuf", "halimay", "", "Abuja"}, {"Tobi Adeyemi", "tobiadeyemi", "", "Lagos"},
	{"Ngozi Okeke", "ngoziokeke", "", "Lagos"}, {"Yusuf Ibrahim", "yusufi", "", "Abuja"}, {"Bisi Oladipo", "bisioladipo", "", "Ibadan"},
	{"Chidi Nnamdi", "chidinnamdi", "", "Lagos"}, {"Kemi Alade", "kemialade", "", "Lagos"}, {"Segun Afolabi", "segunafolabi", "", "Lagos"},
	{"Amina Garba", "aminagarba", "", "Abuja"}, {"Uche Obi", "ucheobi", "", "Port Harcourt"}, {"Lola Coker", "lolacoker", "", "Lagos"},
	{"Ibrahim Sani", "ibrahimsani", "", "Abuja"}, {"Ronke Balogun", "ronkebalogun", "", "Lagos"}, {"Ebuka Eze", "ebukaeze", "", "Lagos"},
	{"Toyin Ojo", "toyinojo", "", "Ibadan"}, {"Ada Onyeka", "adaonyeka", "", "Lagos"}, {"Gbenga Adewale", "gbengaadewale", "", "Lagos"},
	{"Hauwa Lawal", "hauwalawal", "", "Abuja"}, {"Kelechi Iwu", "kelechiiwu", "", "Port Harcourt"}, {"Yemi Odunsi", "yemiodunsi", "", "Lagos"},
	{"Zara Mohammed", "zaramohammed", "", "Lagos"}, {"Dayo Akinola", "dayoakinola", "", "Lagos"}, {"Chioma Agu", "chiomaagu", "", "Lagos"},
	{"Tunde Salami", "tundesalami", "", "Ibadan"}, {"Mariam Abdullahi", "mariamabdul", "", "Abuja"}, {"Victor Etim", "victoretim", "", "Port Harcourt"},
	{"Sade Ogunbiyi", "sadeogunbiyi", "", "Lagos"}, {"Nnamdi Kalu", "nnamdikalu", "", "Lagos"}, {"Folake Adeniran", "folakeadeniran", "", "Lagos"},
	{"Musa Danjuma", "musadanjuma", "", "Abuja"}, {"Precious Ekpo", "preciousekpo", "", "Port Harcourt"}, {"Wale Ogundipe", "waleogundipe", "", "Lagos"},
	{"Ese Omoregie", "eseomoregie", "", "Lagos"}, {"Rotimi Ade", "rotimiade", "", "Lagos"}, {"Joy Nwachukwu", "joynwachukwu", "", "Lagos"},
	{"Hassan Bako", "hassanbako", "", "Abuja"},
}

type place struct {
	address, city string
	lat, lng      float64
}

var places = map[string]place{
	"vi":       {"Adetokunbo Ademola Street, Victoria Island", "Lagos", 6.4281, 3.4219},
	"lekki":    {"Admiralty Way, Lekki Phase 1", "Lagos", 6.4474, 3.4723},
	"ikoyi":    {"Bourdillon Road, Ikoyi", "Lagos", 6.4549, 3.4366},
	"yaba":     {"Herbert Macaulay Way, Yaba", "Lagos", 6.5095, 3.3711},
	"ikeja":    {"Isaac John Street, Ikeja GRA", "Lagos", 6.5806, 3.3550},
	"surulere": {"Adeniran Ogunsanya Street, Surulere", "Lagos", 6.4969, 3.3542},
	"oniru":    {"Oniru Beach Road, Victoria Island", "Lagos", 6.4243, 3.4447},
	"muri":     {"Muri Okunola Park, Victoria Island", "Lagos", 6.4318, 3.4250},
	"lagoon":   {"Five Cowries Terminal, Falomo, Ikoyi", "Lagos", 6.4440, 3.4295},
	"ilashe":   {"Ilashe Beach (boats from Ikoyi)", "Lagos", 6.4025, 3.3436},
	"wuse":     {"Aminu Kano Crescent, Wuse II", "Abuja", 9.0765, 7.4723},
	"maitama":  {"Gana Street, Maitama", "Abuja", 9.0882, 7.4934},
	"bodija":   {"Awolowo Avenue, Bodija", "Ibadan", 7.4352, 3.9110},
	"phgra":    {"Tombia Street, GRA Phase 2", "Port Harcourt", 4.8156, 7.0498},
	"magodo":   {"CMD Road, Magodo", "Lagos", 6.6135, 3.3896},
	"ajah":     {"Abraham Adesanya Estate, Ajah", "Lagos", 6.4669, 3.5683},
}

type demoEvent struct {
	name, description, venue, place string
	day, hour, minute               int
	hours                           float64
	host                            int
	categories                      []string
	tiers                           []tier
}

var free = []tier{{"RSVP", 0, 300, "Free entry. RSVP so the host knows you're coming."}}

var demoEvents = []demoEvent{
	// 10 December
	{"Afrobeats Rooftop Sessions", "An evening of Afrobeats and Amapiano on a rooftop overlooking the lagoon. Two DJs, a live percussionist, and a sunset you'll want to film.",
		"The Deck Rooftop", "lekki", 10, 19, 0, 5, 0, []string{"music", "nightlife"},
		[]tier{{"Regular", 10000, 250, "Entry and a welcome drink."}, {"VIP", 35000, 40, "Reserved seating and bottle service."}}},
	{"Poetry & Wine Night", "Open-mic poetry with a short list of featured poets, plus South African and Nigerian-made wines. Sign up at the door to read.",
		"Paper & Ink Gallery", "yaba", 10, 18, 30, 3, 1, []string{"arts-culture"},
		[]tier{{"Entry", 5000, 80, "Includes one glass of wine."}}},

	// 11 December
	{"Stand-Up Saturdays: Christmas Warm-Up", "Six of Lagos' sharpest new comics test their December material. Expect roasts, office-party stories and a surprise headliner.",
		"Laugh Room", "ikeja", 11, 19, 30, 2.5, 2, []string{"comedy"},
		[]tier{{"Regular", 7500, 150, ""}, {"Front Row", 15000, 30, "The first two rows. You may get picked on."}}},
	{"Lagos Startup Demo Night", "Ten early-stage founders demo what they've built this year, then it's drinks and introductions. Investors and operators welcome.",
		"Co-Lab Hub", "yaba", 11, 17, 30, 3, 6, []string{"tech", "business"}, free},

	// 12 December
	{"Sunrise Yoga on the Beach", "A gentle 75-minute flow as the sun comes up over the Atlantic, followed by fresh coconut water. Mats provided; all levels welcome.",
		"Oniru Beach, by the lifeguard tower", "oniru", 12, 6, 30, 1.5, 7, []string{"health-wellness"},
		[]tier{{"Drop-in", 3000, 60, "Mat and coconut water included."}}},
	{"Lagos Street Food Festival", "Forty vendors, one car park: suya, boli, small chops, asun, puff-puff and more. Live band from 4pm, kids' corner all day.",
		"Landmark Car Park Grounds", "vi", 12, 12, 0, 9, 3, []string{"food", "community"},
		[]tier{{"Day Pass", 3000, 2000, "Entry only. Food is paid for at each stand."}, {"Tasting Pass", 15000, 300, "Ten tasting tokens and a tote bag."}}},
	{"Old Skool Throwback Night", "The 90s and 2000s, all night: Naija hip-hop, R&B and every song you know the words to. Dress the part.",
		"Club Ember", "ikoyi", 12, 22, 0, 5, 0, []string{"nightlife", "music"},
		[]tier{{"Early Bird", 8000, 150, ""}, {"Regular", 12000, 400, ""}, {"Table for 6", 250000, 12, "Reserved table with two bottles."}}},

	// 13 December
	{"Sunday Jazz at Sunset", "Saxophone, keys and upright bass in a candlelit garden. Small plates from the kitchen; bring someone you like talking to.",
		"The Courtyard, Bodija", "bodija", 13, 17, 0, 3.5, 9, []string{"music"},
		[]tier{{"Garden Seat", 8000, 90, ""}, {"Table for 2", 25000, 15, "A table near the band and a shared platter."}}},
	{"Christmas Market at Muri Okunola Park", "Handmade gifts, local designers, cakes and chin chin, face painting and carols on the hour. Free to walk in.",
		"Muri Okunola Park", "muri", 13, 11, 0, 7, 5, []string{"community", "food"}, free},

	// 14 December
	{"Women in Tech Year-End Mixer", "A relaxed evening for women building in tech: lightning talks on what worked in 2026, then food, drinks and real conversations.",
		"Atrium Lounge", "vi", 14, 18, 0, 3, 6, []string{"tech", "community"},
		[]tier{{"Ticket", 5000, 120, "Includes dinner."}}},

	// 15 December
	{"Photography Masterclass: Shooting at Night", "A hands-on evening workshop on low-light photography with a working Lagos photographer. Bring a camera or a recent phone.",
		"Studio 9", "surulere", 15, 17, 0, 3, 11, []string{"education", "arts-culture"},
		[]tier{{"Workshop", 20000, 25, "Includes a photo walk and printed notes."}}},

	// 16 December
	{"Comedy Night in Abuja: Year-End Edition", "Abuja's favourite comics close out the year with a two-hour show, plus music from a live band between sets.",
		"Wuse Arts Hall", "wuse", 16, 19, 0, 3, 5, []string{"comedy"},
		[]tier{{"Regular", 10000, 300, ""}, {"VIP", 25000, 60, "Front seats and a drink."}}},
	{"Founders' Breakfast", "An early breakfast for founders and operators. One honest fireside chat, then small-table conversations over akara and coffee.",
		"Bean & Bloom Café", "ikoyi", 16, 7, 30, 2, 6, []string{"business"},
		[]tier{{"Seat", 10000, 40, "Breakfast included."}}},

	// 17 December
	{"Contemporary Nigerian Art: New Voices", "A group show of twelve emerging Nigerian artists working in paint, textile and photography. Opening night with the artists in the room.",
		"Paper & Ink Gallery", "yaba", 17, 18, 0, 4, 1, []string{"arts-culture"}, free},
	{"Silent Disco at the Park", "Three DJs, three channels, one headset. Switch between Afrobeats, house and throwbacks whenever you like.",
		"Muri Okunola Park", "muri", 17, 19, 0, 4, 0, []string{"nightlife", "music"},
		[]tier{{"Headset + Entry", 7000, 500, "Headset returned at the end of the night."}}},

	// 18 December
	{"Personal Finance Workshop: Plan Your 2027", "Budgeting, saving in naira and dollars, and investing basics, explained plainly by a chartered financial planner. Q&A at the end.",
		"Co-Lab Hub", "yaba", 18, 17, 30, 2.5, 6, []string{"education", "business"},
		[]tier{{"Seat", 5000, 100, "Includes a 2027 budget template."}}},
	{"Port Harcourt Owambe Christmas Party", "Aso ebi encouraged. Live band, jollof, small chops and a dance floor that won't empty. Proceeds support a local children's home.",
		"Garden City Event Centre", "phgra", 18, 16, 0, 6, 10, []string{"community", "music"},
		[]tier{{"Regular", 10000, 400, ""}, {"Table for 8", 120000, 20, "Reserved table with food and drinks."}}},

	// 19 December
	{"Lagos Sunrise 10K Fun Run", "A flat, scenic 10K (or a 5K walk) along the Lekki coastline. Medals for everyone who finishes and breakfast at the end.",
		"Start: Lekki Leisure Lake gate", "lekki", 19, 6, 0, 3, 4, []string{"sports", "health-wellness"},
		[]tier{{"10K Runner", 10000, 600, "Bib, medal and breakfast."}, {"5K Walker", 6000, 400, "Bib, medal and breakfast."}}},
	{"Lagos Thrift Market", "Thirty curated thrift sellers, vintage denim, Ankara two-pieces and sneakers. Bring cash or a transfer app and come early.",
		"The Yard", "yaba", 19, 11, 0, 7, 8, []string{"fashion"}, free},
	{"Amapiano on the Beach", "Sand, speakers and the best of Amapiano from sunset till late. Boats leave Ikoyi from 2pm; return boats run until midnight.",
		"Ilashe Beach", "ilashe", 19, 15, 0, 9, 0, []string{"nightlife", "music"},
		[]tier{{"Beach + Return Boat", 30000, 250, "Return boat from Five Cowries included."}, {"Cabana for 6", 400000, 8, "Shaded cabana, drinks and boat."}}},

	// 20 December
	{"Jollof Wars: Ghana vs Nigeria Cook-Off", "Six chefs, two countries, one pot each. You taste, you vote, the winner takes the trophy home. Bragging rights for a year.",
		"The Courtyard Garden", "ikeja", 20, 13, 0, 5, 3, []string{"food"},
		[]tier{{"Taster", 7500, 300, "Tastes of all six pots and a vote."}}},
	{"Outdoor Movie Night: Christmas Classics", "Bring a blanket. Two family Christmas films on a big screen under the stars, with popcorn and hot chocolate on sale.",
		"Magodo Residents' Park", "magodo", 20, 18, 30, 4, 11, []string{"film", "community"},
		[]tier{{"Adult", 4000, 250, ""}, {"Child (under 12)", 2000, 150, ""}}},
	{"Lagos Gospel Christmas Concert", "Choirs and gospel artists from across Lagos in one night of praise, carols and celebration. Family-friendly.",
		"Grace Hall", "surulere", 20, 17, 0, 4, 9, []string{"music", "community"}, free},

	// 21 December
	{"Sound Bath & Breathwork", "Slow down before the holidays: guided breathwork followed by a 45-minute sound bath with crystal bowls and gongs.",
		"Stillwater Studio", "ikoyi", 21, 10, 0, 2, 7, []string{"health-wellness"},
		[]tier{{"Session", 12000, 30, "Mats and blankets provided."}}},
	{"Ankara Fashion Pop-Up", "Twelve independent designers showing and selling their holiday collections, with a mini runway at 4pm.",
		"Atrium Lounge", "vi", 21, 12, 0, 6, 8, []string{"fashion"}, free},

	// 22 December
	{"Nollywood Shorts: Screening & Q&A", "Five short films by new Nigerian directors, followed by a conversation with three of the filmmakers.",
		"Cinema Room", "yaba", 22, 18, 0, 3, 11, []string{"film", "arts-culture"},
		[]tier{{"Seat", 3500, 120, ""}}},
	{"Neon Nights Ikoyi", "A glow party: neon face paint at the door, UV lights and a DJ who only plays bangers.",
		"Club Ember", "ikoyi", 22, 22, 0, 5, 0, []string{"nightlife"},
		[]tier{{"Regular", 10000, 400, "Face paint included."}, {"VIP", 30000, 60, "Raised section and a bottle."}}},

	// 23 December
	{"Carols by Candlelight", "Candles, a community choir and the carols everyone knows. Mince pies and zobo after. Bring the whole family.",
		"Maitama Amphitheatre", "maitama", 23, 18, 0, 2.5, 5, []string{"music", "community"}, free},
	{"Beach Volleyball Open", "Mixed doubles tournament on the sand. Register a team or come to watch, with music and food stalls all day.",
		"Oniru Beach", "oniru", 23, 9, 0, 8, 4, []string{"sports"},
		[]tier{{"Team of 2", 20000, 32, "Team entry, shirts included."}, {"Spectator", 1000, 500, "Watch from the sand all day."}}},

	// 24 December
	{"Christmas Eve Boat Party", "Three hours on the lagoon with a DJ, a sunset and a city lit up for Christmas. Boards at Five Cowries; arrive 30 minutes early.",
		"Five Cowries Terminal", "lagoon", 24, 16, 0, 3, 0, []string{"nightlife"},
		[]tier{{"Boarding Pass", 45000, 120, "Drinks and small chops on board."}}},
	{"Toy Drive & Family Fun Day", "Bring a new toy for a child who needs one, then stay for bouncy castles, games and face painting. Free entry with a toy.",
		"Ajah Community Field", "ajah", 24, 11, 0, 5, 5, []string{"community"}, free},

	// 25 December
	{"Christmas Day Community Lunch", "No one should eat alone on Christmas. A long table, home-cooked food and good company. Volunteers welcome too.",
		"St. Agnes Hall", "surulere", 25, 13, 0, 4, 3, []string{"community", "food"}, free},

	// 26 December
	{"Boxing Day Brunch & Mimosas", "A slow brunch to recover from Christmas: pancakes, plantain, eggs any way and bottomless mimosas.",
		"Bean & Bloom Café", "ikoyi", 26, 11, 0, 3, 3, []string{"food"},
		[]tier{{"Brunch", 18000, 80, "Brunch and two hours of mimosas."}}},
	{"Detty December Block Party", "A whole street, two stages and the best of Afrobeats, Amapiano and Afro-house. Food trucks from 6pm.",
		"Ozumba Mbadiwe Avenue Block", "vi", 26, 18, 0, 7, 0, []string{"nightlife", "music"},
		[]tier{{"Early Bird", 15000, 500, ""}, {"Regular", 25000, 1500, ""}, {"VIP", 75000, 200, "VIP deck with its own bar."}}},

	// 27 December
	{"5-a-Side Football Tournament", "Sixteen teams, one trophy. Group stage in the morning, knockouts after lunch. Referees, water and medals provided.",
		"Astro Turf Arena", "surulere", 27, 8, 0, 9, 4, []string{"sports"},
		[]tier{{"Team Entry", 50000, 16, "Up to 8 players per team."}, {"Spectator", 1000, 400, "Watch every match."}}},
	{"Stand-Up Saturdays: Year in Review", "Our comics take on everything that happened in 2026. Nothing is off-limits.",
		"Laugh Room", "ikeja", 27, 19, 30, 2.5, 2, []string{"comedy"},
		[]tier{{"Regular", 7500, 150, ""}, {"Front Row", 15000, 30, ""}}},
	{"Highlife & Palm Wine Evening", "A live highlife band, fresh palm wine and pepper soup in a garden in Bodija. The kind of night your parents talk about.",
		"The Courtyard, Bodija", "bodija", 27, 17, 0, 4, 9, []string{"music", "food"},
		[]tier{{"Entry", 6000, 150, "One calabash of palm wine included."}}},

	// 28 December
	{"Open Studio Day at Yaba Art Collective", "Twenty artists open their studios to the public. Watch work in progress, meet the artists and buy straight from them.",
		"Yaba Art Collective", "yaba", 28, 11, 0, 6, 1, []string{"arts-culture"}, free},
	{"Abuja Food & Music Picnic", "Picnic blankets, a live acoustic band, and food vendors from across the north and south. Kids welcome.",
		"Maitama Gardens", "maitama", 28, 13, 0, 5, 5, []string{"food", "music"},
		[]tier{{"Adult", 5000, 400, ""}, {"Child (under 12)", 2000, 200, "With an adult."}}},

	// 29 December
	{"Christmas Fitness Bootcamp", "Work off the jollof: a high-energy outdoor bootcamp for all levels, led by three Lagos trainers.",
		"Lekki Leisure Lake", "lekki", 29, 7, 0, 1.5, 7, []string{"health-wellness", "sports"},
		[]tier{{"Session", 5000, 100, "Water and a smoothie after."}}},
	{"Acoustic Nights: Unplugged", "Five singer-songwriters, no backing tracks, just voices and guitars in a small room. Seats are limited.",
		"The Listening Room", "ikoyi", 29, 19, 0, 3, 9, []string{"music"},
		[]tier{{"Seat", 10000, 70, ""}}},

	// 30 December
	{"Book Swap & Coffee Morning", "Bring a book you loved, leave with one someone else loved. Coffee and pastries on the house till they run out.",
		"Bean & Bloom Café", "ikoyi", 30, 10, 0, 3, 1, []string{"community", "education"}, free},
	{"Pre-New Year Rave", "The warm-up before the countdown: techno and Afro-house in a converted warehouse until 4am.",
		"The Warehouse", "ikeja", 30, 22, 0, 6, 0, []string{"nightlife", "music"},
		[]tier{{"Regular", 15000, 600, ""}, {"VIP", 40000, 80, ""}}},

	// 31 December
	{"New Year's Eve Countdown on the Island", "See in 2027 with live performances, a fireworks display at midnight and a DJ until sunrise.",
		"Landmark Car Park Grounds", "vi", 31, 20, 0, 9, 0, []string{"nightlife", "music"},
		[]tier{{"General", 25000, 3000, ""}, {"VIP", 100000, 300, "VIP deck, drinks and the best view of the fireworks."}, {"Table for 10", 1500000, 15, "Reserved table with bottles and food."}}},
	{"Crossover Service & Thanksgiving", "End the year in praise: worship, testimonies and prayers into the new year, with light refreshments after midnight.",
		"Grace Hall", "surulere", 31, 21, 0, 4, 9, []string{"community"}, free},
	{"Abuja New Year's Eve Gala", "Black tie, a three-course dinner, a live band and a midnight toast to 2027.",
		"Maitama Grand Ballroom", "maitama", 31, 19, 30, 6, 5, []string{"nightlife", "food"},
		[]tier{{"Seat", 80000, 250, "Dinner and a glass of champagne at midnight."}, {"Table for 10", 750000, 20, ""}}},
}
