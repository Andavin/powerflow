package main

import (
	"log/slog"
	"time"
)

// maxEnergyGap is the longest gap between received readings that one energy
// row may bridge. Missed polls on weak Wi-Fi are normal and a catch-up row
// over a few minutes keeps every Wh with the right average power; a longer
// outage would pile its energy into one moment, so it is not bridged and is
// left to a backfill from the lifetime counter (wall_connector_stats).
const maxEnergyGap = 5 * time.Minute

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
	logger   *slog.Logger
	last     float64
	lastTS   time.Time
	primed   bool
}

// newSessionEnergyCounter sizes the sanity ceiling from the breaker rating in
// amps (0 = unknown, use the whole-panel fallback). A nil logger uses the default.
func newSessionEnergyCounter(breakerRating int, logger *slog.Logger) *sessionEnergyCounter {
	ceiling := float64(globalCeilingWatts)
	if breakerRating > 0 {
		ceiling = float64(breakerRating) * mainsVoltage * ceilingSafetyFactor
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &sessionEnergyCounter{ceilingW: ceiling, logger: logger}
}

// observe records a counter reading and returns the delta since the previous
// one, if there is a row to write. A drop in the counter is taken as a new
// session.
func (c *sessionEnergyCounter) observe(wh float64, ts time.Time) (extEnergyDelta, bool) {
	return c.observeSession(wh, ts, false)
}

// observeSession is observe with the caller's own new-session signal (e.g. the
// device's session clock went backwards), which catches a new session that
// passed the old one's total before this reading arrived.
func (c *sessionEnergyCounter) observeSession(wh float64, ts time.Time, newSession bool) (extEnergyDelta, bool) {
	prev, prevTS, primed := c.last, c.lastTS, c.primed
	c.last, c.lastTS, c.primed = wh, ts, true
	if !primed {
		return extEnergyDelta{}, false
	}
	periodMs := float64(ts.Sub(prevTS).Milliseconds())
	if periodMs <= 0 {
		return extEnergyDelta{}, false
	}

	if gap := ts.Sub(prevTS); gap > maxEnergyGap {
		c.logger.Warn("energy gap too long to bridge; baseline restarted (backfill from the lifetime counter)",
			"gap", gap.Round(time.Second), "from", prevTS, "to", ts, "max", maxEnergyGap)
		return extEnergyDelta{}, false
	}

	delta := wh - prev
	if newSession || delta < 0 {
		// A new session restarted the counter: everything it now shows was
		// delivered since the reset.
		delta = wh
	}
	if delta == 0 {
		return extEnergyDelta{}, false
	}
	avgW := delta * msPerHour / periodMs
	if avgW > c.ceilingW {
		c.logger.Warn("energy delta exceeds power ceiling; skipping and rebasing",
			"delta_wh", delta, "avg_w", avgW, "ceiling_w", c.ceilingW)
		return extEnergyDelta{}, false
	}
	return extEnergyDelta{wh: delta, periodMs: periodMs, avgW: avgW}, true
}

// plausibleSince reports whether wh could have been delivered within seconds
// without exceeding the power ceiling.
func (c *sessionEnergyCounter) plausibleSince(wh, seconds float64) bool {
	if wh <= 0 {
		return true
	}
	return seconds > 0 && wh*3600/seconds <= c.ceilingW
}
