package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

var (
	replayFrom = time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC)
	replayTo   = time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	testSpan   = SpanConfig{TopicPrefix: "ebus/5", DeviceID: "dev-1"}
)

func at(hms string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, "2026-11-29T"+hms+"Z")
	if err != nil {
		panic(err)
	}
	return t
}

// coreDescription is a panel $description whose only node is core/voltage, so
// core becomes ready as soon as one voltage reading arrives.
func coreDescription(t *testing.T) []byte {
	return mustMarshal(t, DeviceDescription{Nodes: map[string]NodeSchema{
		"core": {Properties: map[string]PropertySchema{"voltage": {Datatype: "float"}}},
	}})
}

func feed(t *testing.T, r *replayer, recs ...logRecord) {
	t.Helper()
	for _, rec := range recs {
		if err := r.handle(rec); err != nil {
			t.Fatalf("handle %s: %v", rec.Topic, err)
		}
	}
	r.finish()
}

// The core promise: a replayed message produces the collector's row at the
// logged time (to the nanosecond), never at the wall-clock time of the replay.
func TestReplayer_WritesRowsAtTheLoggedTime(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil) // never contacted: nothing is sent here
	r := newReplayer(testSpan, qw, replayFrom, replayTo, 5*time.Second, testLogger())
	logged := at("13:24:47.123456")

	feed(t, r,
		logRecord{TS: at("13:24:46"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: logged, Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)

	out := qw.buf.String()
	if !strings.HasPrefix(out, "panel_core,") {
		t.Fatalf("expected a panel_core row, got:\n%s", out)
	}
	if want := fmt.Sprintf(" %d\n", logged.UnixNano()); !strings.HasSuffix(out, want) {
		t.Errorf("row not stamped at the logged time %v:\n%s", logged, out)
	}
}

// Only messages in [from, to) are replayed: one just before the window and one
// exactly at its end produce nothing.
func TestReplayer_OnlyReplaysTheHalfOpenWindow(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	r := newReplayer(testSpan, qw, replayFrom, replayTo, 5*time.Second, testLogger())

	feed(t, r,
		logRecord{TS: at("12:59:59"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("1")},
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:30:00"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("2")},
		logRecord{TS: at("14:00:00"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("3")},
	)

	lines := strings.Split(strings.TrimSpace(qw.buf.String()), "\n")
	if len(lines) != 1 || !strings.HasSuffix(lines[0], fmt.Sprintf(" %d", at("13:30:00").UnixNano())) {
		t.Errorf("want exactly one row, at 13:30:00; got:\n%s", qw.buf.String())
	}
}

// A window that starts mid-stream has no $description of its own (the panel
// only publishes it on connect). The latest one before the window is applied
// at its start, otherwise every in-window update would sit in the
// pre-description buffer and nothing would be written.
func TestReplayer_PrimesTheLatestDescriptionFromBeforeTheWindow(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	r := newReplayer(testSpan, qw, replayFrom, replayTo, 5*time.Second, testLogger())

	feed(t, r,
		logRecord{TS: at("12:00:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:10:00"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)

	out := qw.buf.String()
	if !strings.HasPrefix(out, "panel_core,") || !strings.HasSuffix(out, fmt.Sprintf(" %d\n", at("13:10:00").UnixNano())) {
		t.Errorf("want one panel_core row at 13:10:00; got:\n%s", out)
	}
}

// Energy deltas come from flush cycles that run every write interval. The
// replay runs that cadence in logged time, so two counter readings 5 s apart
// yield one power_usage row with a 5000 ms period at the second reading,
// exactly as the live collector would have written it.
func TestReplayer_RunsFlushCyclesInLoggedTimeForEnergyDeltas(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	r := newReplayer(testSpan, qw, replayFrom, replayTo, 5*time.Second, testLogger())
	lugDesc := mustMarshal(t, DeviceDescription{Nodes: map[string]NodeSchema{
		"lugs-upstream": {Properties: map[string]PropertySchema{
			"imported-energy": {Datatype: "float"}, "exported-energy": {Datatype: "float"},
		}},
	}})

	feed(t, r,
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: lugDesc},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/lugs-upstream/imported-energy", Payload: []byte("100.0")},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/lugs-upstream/exported-energy", Payload: []byte("0.0")},
		logRecord{TS: at("13:00:06"), Topic: "ebus/5/dev-1/lugs-upstream/imported-energy", Payload: []byte("103.0")},
	)

	var usage []string
	for _, l := range strings.Split(strings.TrimSpace(qw.buf.String()), "\n") {
		if strings.HasPrefix(l, "power_usage,") {
			usage = append(usage, l)
		}
	}
	if len(usage) != 1 {
		t.Fatalf("want 1 power_usage row, got %d:\n%s", len(usage), qw.buf.String())
	}
	if !strings.Contains(usage[0], "period=5000") || !strings.HasSuffix(usage[0], fmt.Sprintf(" %d", at("13:00:06").UnixNano())) {
		t.Errorf("want period=5000 stamped 13:00:06, got:\n%s", usage[0])
	}
}

// Replayed rows hold the same columns a live collector with the same config
// would write: with span.strict_schema on, undeclared properties are dropped.
func TestReplayer_HonorsStrictSchemaLikeTheLiveCollector(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	span := testSpan
	span.StrictSchema = true
	r := newReplayer(span, qw, replayFrom, replayTo, 5*time.Second, testLogger())

	feed(t, r,
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/mystery", Payload: []byte("9")},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)

	if out := qw.buf.String(); strings.Contains(out, "mystery") || !strings.Contains(out, "voltage=") {
		t.Errorf("strict schema should keep voltage and drop the undeclared property:\n%s", out)
	}
}

// With a table suffix, every row goes to the suffixed (staging) table, so a
// replay can be validated before anything reaches the production tables.
func TestQuestDBWriter_TableSuffixRenamesEveryTargetTable(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	qw.SetTableSuffix("_replay")
	ts := at("13:00:00")

	qw.WriteNodeUpdate("c1", map[string]interface{}{"active-power": 5.0}, ts, true, "circuit")
	qw.WriteEnergyDeltas([]EnergyDelta{{NodeID: "c1", NodeType: "circuit", Name: "Fridge", ExportedWh: 1, PeriodMs: 5000, Timestamp: ts}})

	lines := strings.Split(strings.TrimSpace(qw.buf.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "circuits_replay,") || !strings.HasPrefix(lines[1], "power_usage_replay,") {
		t.Errorf("rows not sent to suffixed tables:\n%s", qw.buf.String())
	}
}
