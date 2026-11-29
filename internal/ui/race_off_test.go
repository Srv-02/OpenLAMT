//go:build !race

package ui

// raceScale stretches test timeouts under the race detector (race_on_test.go).
const raceScale = 1
