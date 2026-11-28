//go:build race

package ui

// raceScale stretches test timeouts: the race detector slows the code by an order of magnitude.
const raceScale = 10
