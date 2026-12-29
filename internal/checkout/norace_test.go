//go:build !race

package checkout

// raceEnabled is true under go test -race, which slows everything several
// times over: load tests skip themselves (run them without -race).
const raceEnabled = false
