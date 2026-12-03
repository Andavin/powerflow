package main

import "time"

// extEnergyDelta is energy delivered over one period, ready for ext_power_usage.
type extEnergyDelta struct {
	wh       float64
	periodMs float64
	avgW     float64
}

// sessionEnergyCounter turns a per-session energy counter (one that restarts
// near zero when a new charging session starts, like the Wall Connector's
// session_energy_wh) into per-period deltas. It follows the SPAN collector's
// energy rules: the first reading only sets the baseline, idle periods write no
// row, and a delta implying more power than the breaker can carry is dropped.
type sessionEnergyCounter struct {
	ceilingW float64
	last     float64
	lastTS   time.Time
	primed   bool
}

// newSessionEnergyCounter sizes the sanity ceiling from the breaker rating in
// amps (0 = unknown, use the whole-panel fallback).
func newSessionEnergyCounter(breakerRating int) *sessionEnergyCounter {
	ceiling := float64(globalCeilingWatts)
	if breakerRating > 0 {
		ceiling = float64(breakerRating) * mainsVoltage * ceilingSafetyFactor
	}
	return &sessionEnergyCounter{ceilingW: ceiling}
}

// observe records a counter reading and returns the delta since the previous
// one, if there is a row to write.
func (c *sessionEnergyCounter) observe(wh float64, ts time.Time) (extEnergyDelta, bool) {
	prev, prevTS, primed := c.last, c.lastTS, c.primed
	c.last, c.lastTS, c.primed = wh, ts, true
	if !primed {
		return extEnergyDelta{}, false
	}
	periodMs := float64(ts.Sub(prevTS).Milliseconds())
	if periodMs <= 0 {
		return extEnergyDelta{}, false
	}

	delta := wh - prev
	if delta < 0 {
		// A new session restarted the counter: everything it now shows was
		// delivered since the reset.
		delta = wh
	}
	if delta == 0 {
		return extEnergyDelta{}, false
	}
	avgW := delta * msPerHour / periodMs
	if avgW > c.ceilingW {
		return extEnergyDelta{}, false
	}
	return extEnergyDelta{wh: delta, periodMs: periodMs, avgW: avgW}, true
}
