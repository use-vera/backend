//go:build integration && race

package door_test

// The race detector slows everything several times over; timings are only
// held to the 50 ms promise without it.
const raceDetector = true
