//go:build race

package core

// raceEnabled: the race detector's shadow memory does not fit under the PDF child's RLIMIT_DATA.
const raceEnabled = true
