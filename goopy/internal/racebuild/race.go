//go:build race

package racebuild

// Slowdown is how many times slower than a plain build the race detector makes
// the code under test. A wall-clock bound in a test is multiplied by it, so the
// bound stays a check on how the work grows, not on how fast the build runs.
const Slowdown = 10
