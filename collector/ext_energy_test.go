package main

import (
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)

func TestSessionEnergyCounter_FirstReadingOnlySetsBaseline(t *testing.T) {
	c := newSessionEnergyCounter(60)
	if _, ok := c.observe(5000, t0); ok {
		t.Error("first reading produced a delta; it must only set the baseline")
	}
}

func TestSessionEnergyCounter_EmitsIncreaseWithPeriodAndAveragePower(t *testing.T) {
	c := newSessionEnergyCounter(60)
	c.observe(5000, t0)
	d, ok := c.observe(5016, t0.Add(5*time.Second))
	if !ok {
		t.Fatal("no delta for a rising counter")
	}
	if d.wh != 16 || d.periodMs != 5000 {
		t.Errorf("delta = %+v, want 16 Wh over 5000 ms", d)
	}
	if math.Abs(d.avgW-11520) > 1e-9 { // 16 Wh in 5 s = 11.52 kW
		t.Errorf("avg power = %v W, want 11520", d.avgW)
	}
}

func TestSessionEnergyCounter_SkipsZeroDeltaButAdvancesBaseline(t *testing.T) {
	c := newSessionEnergyCounter(60)
	c.observe(5000, t0)
	if _, ok := c.observe(5000, t0.Add(5*time.Second)); ok {
		t.Error("an unchanged counter produced a row; idle periods must not fill the table")
	}
	d, ok := c.observe(5010, t0.Add(10*time.Second))
	if !ok || d.periodMs != 5000 {
		t.Errorf("delta after idle = %+v (ok=%v), want a 5000 ms period from the last reading", d, ok)
	}
}

// The session counter drops back toward zero when a new session starts. The
// energy since that reset is the new reading itself; the old session's energy
// up to the previous reading was already counted.
func TestSessionEnergyCounter_NewSessionCountsEnergySinceReset(t *testing.T) {
	c := newSessionEnergyCounter(60)
	c.observe(4794.5, t0)
	d, ok := c.observe(12.5, t0.Add(5*time.Second))
	if !ok || d.wh != 12.5 {
		t.Errorf("delta across a session reset = %+v (ok=%v), want 12.5 Wh", d, ok)
	}
	if _, ok := c.observe(0, t0.Add(10*time.Second)); ok {
		t.Error("a reset to exactly zero produced a row")
	}
}

// A delta implying more power than the breaker can carry is a glitch (or a
// counter jump after a long gap): drop it and rebase rather than write it.
func TestSessionEnergyCounter_DropsDeltaAboveBreakerCeiling(t *testing.T) {
	c := newSessionEnergyCounter(60) // 60 A × 240 V × 1.5 = 21.6 kW
	c.observe(1000, t0)
	if d, ok := c.observe(1100, t0.Add(5*time.Second)); ok { // 72 kW
		t.Errorf("implausible delta emitted: %+v", d)
	}
	d, ok := c.observe(1116, t0.Add(10*time.Second))
	if !ok || d.wh != 16 {
		t.Errorf("delta after the dropped one = %+v (ok=%v), want 16 Wh from the rebased baseline", d, ok)
	}
}

func TestSessionEnergyCounter_UnknownBreakerUsesWholePanelCeiling(t *testing.T) {
	c := newSessionEnergyCounter(0)
	c.observe(1000, t0)
	if _, ok := c.observe(1100, t0.Add(5*time.Second)); !ok { // 72 kW < 100 kW
		t.Error("72 kW delta dropped with no breaker rating; the fallback ceiling is 100 kW")
	}
}
