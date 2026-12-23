// Package clock is the one way product code reads the time.
//
// The rule: only a limit from the handed-in clock may turn passing time into
// a failure; product code never reads or waits on time any other way.
// TestProductLimitsUseTheClock holds every non-test file to it, with a list
// of the calls still allowed that only shrinks.
//
// This is the real clock only: the machine's wall time. A span read with it
// across a machine's sleep counts the sleep, as the record does, where Go's
// monotonic reading would leave it out on some systems.
//
// It imports nothing of the module, so every package may use it.
package clock

import "time"

// Now is the machine's wall time, without Go's monotonic reading: a span
// taken from it (Sub, Since) is the wall span, the same one the record's
// times give.
func Now() time.Time {
	return time.Now().Round(0)
}

// Since is how long ago t was on the wall clock, never below zero: a wall
// clock set back reads as no time passed, not as a span before t.
func Since(t time.Time) time.Duration {
	return max(0, Now().Sub(t.Round(0)))
}

// AfterFunc runs f once d has passed, unless stop is called first. It is the
// real timer to hand to what limits a wait on the outside: a test hands its
// own.
func AfterFunc(d time.Duration, f func()) (stop func() bool) {
	return time.AfterFunc(d, f).Stop
}
