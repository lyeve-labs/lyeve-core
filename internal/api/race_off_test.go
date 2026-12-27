//go:build !race

package api

// raceEnabled reports a run under the race detector, which slows a password
// compare about twelvefold.
const raceEnabled = false
