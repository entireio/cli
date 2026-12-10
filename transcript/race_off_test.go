//go:build !race

package transcript

// raceEnabled is whether the race detector is on; it slows the adapters
// down several times, so timing tests allow for it.
const raceEnabled = false
