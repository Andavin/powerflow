package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// filterToAllowed keeps declared properties, pinned columns, and name; drops
// anything else a described node published.
func TestFilterToAllowed(t *testing.T) {
	declared := map[string]bool{"active-power": true, "relay": true}
	pins := map[string]bool{"imported_energy": true}
	props := map[string]interface{}{
		"active-power":    1.0,      // declared → keep
		"relay":           "CLOSED", // declared → keep
		"imported-energy": 5.0,      // pinned column (imported_energy) → keep
		"name":            "Fridge", // always kept (powerflow reads it)
		"mystery-field":   9.0,      // undeclared + unpinned → drop
	}
	out := filterToAllowed("c1", props, declared, pins, testLogger())

	for _, k := range []string{"active-power", "relay", "imported-energy", "name"} {
		if _, ok := out[k]; !ok {
			t.Errorf("%q should be kept", k)
		}
	}
	if _, ok := out["mystery-field"]; ok {
		t.Error("undeclared, unpinned property should be dropped")
	}
}

// allPinnedColumns unions every table's pins (protecting powerflow columns).
func TestAllPinnedColumnsIncludesCritical(t *testing.T) {
	pins := allPinnedColumns()
	for _, col := range []string{"active_power", "relay", "imported_energy", "breaker_rating"} {
		if !pins[col] {
			t.Errorf("expected %q in pinned columns", col)
		}
	}
}

// captureServer records every /write body QuestDB would receive.
func captureServer(t *testing.T) (*httptest.Server, func() string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv, func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(bodies, "")
	}
}

// lugReadings puts two upstream-lug counter readings 5 s apart into state, with
// the energy baseline taken from the first, and returns the batch for the second.
func lugReadings(t *testing.T, tracker *EnergyTracker) (*State, []pendingWrite) {
	t.Helper()
	clk := newFakeClock()
	s := newPostDescState(t, time.Hour)
	s.SetClock(clk.Now)
	s.Update("lugs-upstream", "imported-energy", []byte("100.0"))
	s.Update("lugs-upstream", "exported-energy", []byte("0.0"))
	tracker.Process(s) // baseline
	clk.Advance(5 * time.Second)
	s.Update("lugs-upstream", "imported-energy", []byte("103.0"))
	return s, []pendingWrite{{nodeID: "lugs-upstream", props: s.NodeValues("lugs-upstream"), ts: clk.Now()}}
}

// Characterization: one flush writes the batch's node snapshots plus the energy
// deltas they imply, and sends them to QuestDB in one request.
func TestFlushBatch_SendsNodeRowsAndEnergyDeltas(t *testing.T) {
	srv, sent := captureServer(t)
	qw := testWriter(t, srv.URL, nil)
	tracker := newTestEnergyTracker()
	s, batch := lugReadings(t, tracker)

	var count uint64
	flushBatch(batch, qw, tracker, s, false, allPinnedColumns(), testLogger(), &count)

	body := sent()
	if !strings.Contains(body, "panel_lugs,") {
		t.Errorf("no panel_lugs row sent:\n%s", body)
	}
	if !strings.Contains(body, "power_usage,") {
		t.Errorf("no power_usage delta sent:\n%s", body)
	}
	if count != 1 {
		t.Errorf("flush count = %d, want 1", count)
	}
}

// bufferBatch does a flush cycle's work (node rows + energy deltas) into the
// writer's buffer but sends nothing, so replay can batch many cycles per send.
func TestBufferBatch_BuffersRowsAndDeltasWithoutSending(t *testing.T) {
	srv, sent := captureServer(t)
	qw := testWriter(t, srv.URL, nil)
	tracker := newTestEnergyTracker()
	s, batch := lugReadings(t, tracker)

	deltas := bufferBatch(batch, qw, tracker, s, false, allPinnedColumns(), testLogger())

	if deltas != 1 {
		t.Errorf("deltas = %d, want 1", deltas)
	}
	if body := sent(); body != "" {
		t.Errorf("bufferBatch sent a request:\n%s", body)
	}
	if !strings.Contains(qw.buf.String(), "panel_lugs,") || !strings.Contains(qw.buf.String(), "power_usage,") {
		t.Errorf("buffer missing rows:\n%s", qw.buf.String())
	}
}

// "span-collector replay ..." routes to the replay command; anything else is
// left for the collector's own flags, so normal startup is unchanged.
func TestRunSubcommand_RoutesReplayAndLeavesCollectorFlagsAlone(t *testing.T) {
	var out, errb bytes.Buffer
	if code, ok := runSubcommand([]string{"replay"}, nil, &out, &errb); !ok || code != 2 {
		t.Errorf("replay: ok = %v, code = %d; want it handled, exiting 2 for the missing window", ok, code)
	}
	for _, args := range [][]string{nil, {"-config", "/config/config.yml"}, {"-version"}} {
		if _, ok := runSubcommand(args, nil, &out, &errb); ok {
			t.Errorf("%q must be left to the collector's flags", args)
		}
	}
}
