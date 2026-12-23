//go:build !race

package organizer

// raceEnabled is true under go test -race, which slows everything several
// times over: timing tests skip themselves.
const raceEnabled = false
