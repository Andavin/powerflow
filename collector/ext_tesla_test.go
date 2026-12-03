package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeWallConnector serves the testdata fixtures at the charger's API paths.
// Tests may override a path's body (or status) through the maps.
type fakeWallConnector struct {
	bodies map[string]string
	status map[string]int
}

func newFakeWallConnector(t *testing.T) (*fakeWallConnector, *httptest.Server) {
	t.Helper()
	f := &fakeWallConnector{bodies: map[string]string{}, status: map[string]int{}}
	for _, name := range []string{"vitals", "version", "lifetime", "wifi_status"} {
		b, err := os.ReadFile("testdata/wallconnector_" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		f.bodies["/api/1/"+name] = string(b)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := f.status[r.URL.Path]; code != 0 {
			w.WriteHeader(code)
			return
		}
		body, ok := f.bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func TestWallConnectorClient_ReadsSerialFromVersion(t *testing.T) {
	_, srv := newFakeWallConnector(t)
	c := newWallConnectorClient(strings.TrimPrefix(srv.URL, "http://"))

	v, err := c.version(context.Background())
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v.Serial != "TESTSERIAL0001" || v.Firmware != "26.34.0+g1a5f79be65b2b4" {
		t.Errorf("version = %+v", v)
	}
}

func TestWallConnectorClient_ErrorsOnHTTPFailureOrMissingSerial(t *testing.T) {
	f, srv := newFakeWallConnector(t)
	c := newWallConnectorClient(strings.TrimPrefix(srv.URL, "http://"))

	f.status["/api/1/vitals"] = http.StatusServiceUnavailable
	if _, err := c.get(context.Background(), "vitals"); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("vitals on HTTP 503: err = %v, want one naming the status", err)
	}

	f.bodies["/api/1/version"] = `{"firmware_version":"1.0"}`
	if _, err := c.version(context.Background()); err == nil || !strings.Contains(err.Error(), "serial") {
		t.Errorf("version without serial: err = %v, want one naming the serial", err)
	}
}

// loadFixture decodes a testdata fixture the way the client decodes responses.
func loadFixture(t *testing.T, name string) map[string]interface{} {
	t.Helper()
	b, err := os.ReadFile("testdata/wallconnector_" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBuildFieldsLine_WritesKnownFieldsWithTheirTypes(t *testing.T) {
	m := loadFixture(t, "vitals")
	delete(m, "grid_hz")    // a field a firmware stopped sending
	m["mcu_temp_c"] = "hot" // a field that changed type

	line := buildFieldsLine("wall_connector_vitals", map[string]string{"device_id": "TESTSERIAL0001"},
		wallConnectorVitalsFields, m, t0)

	if !strings.HasPrefix(line, "wall_connector_vitals,device_id=TESTSERIAL0001 ") {
		t.Errorf("line prefix wrong: %s", line)
	}
	for _, want := range []string{
		"vehicle_connected=t", "contactor_closed=t", "evse_state=11i", "session_s=1820i",
		"current_a=47.7", "voltage_b=121", "session_energy_wh=5612.5",
		`current_alerts="[]"`, `evse_not_ready_reasons="[1]"`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("line lacks %s:\n%s", want, line)
		}
	}
	for _, absent := range []string{"future_field", "grid_hz", "mcu_temp_c", "relay_k1_v"} {
		if strings.Contains(line, absent) {
			t.Errorf("line has %s, which must be skipped:\n%s", absent, line)
		}
	}
}

func newTestSource(t *testing.T, cfg ExtSourceConfig) (*fakeWallConnector, *wallConnectorSource) {
	t.Helper()
	f, srv := newFakeWallConnector(t)
	cfg.Type = "tesla-wall-connector"
	cfg.Address = strings.TrimPrefix(srv.URL, "http://")
	if err := cfg.resolve(); err != nil {
		t.Fatal(err)
	}
	return f, newWallConnectorSource(cfg, quietLogger(), newExtIDClaims())
}

func linesFor(lines []extLine, table string) []string {
	var out []string
	for _, l := range lines {
		if l.table == table {
			out = append(out, l.line)
		}
	}
	return out
}

func TestWallConnectorSource_FirstPollWritesCircuitVitalsAndStats(t *testing.T) {
	_, src := newTestSource(t, ExtSourceConfig{BreakerRating: 60})

	lines, err := src.poll(context.Background(), t0)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	circ := linesFor(lines, "ext_circuits")
	if len(circ) != 1 {
		t.Fatalf("ext_circuits lines = %d, want 1", len(circ))
	}
	// 241.7 V × 47.6 A = 11504.92 W, negative because the charger consumes.
	for _, want := range []string{"circuit_id=tesla-wc-TESTSERIAL0001", `name=Tesla\ Wall\ Connector`,
		"active_power=-11504.92,", "current=47.6,", "voltage=241.7,", "exported_energy=20768"} {
		if !strings.Contains(circ[0], want) {
			t.Errorf("ext_circuits line lacks %s:\n%s", want, circ[0])
		}
	}
	if n := len(linesFor(lines, "wall_connector_vitals")); n != 1 {
		t.Errorf("vitals lines = %d, want 1", n)
	}
	stats := linesFor(lines, "wall_connector_stats")
	if len(stats) != 1 || !strings.Contains(stats[0], "wifi_rssi=-79i") || !strings.Contains(stats[0], `firmware_version="26.34.0`) {
		t.Errorf("stats lines = %v, want one with Wi-Fi and firmware", stats)
	}
	if n := len(linesFor(lines, "ext_power_usage")); n != 0 {
		t.Errorf("first poll wrote %d usage rows; it only sets the energy baseline", n)
	}
}

func TestWallConnectorSource_WritesUsageAndThrottlesStats(t *testing.T) {
	f, src := newTestSource(t, ExtSourceConfig{})
	if _, err := src.poll(context.Background(), t0); err != nil {
		t.Fatal(err)
	}
	f.bodies["/api/1/vitals"] = strings.Replace(f.bodies["/api/1/vitals"], `"session_energy_wh": 5612.5`, `"session_energy_wh": 5628.5`, 1)

	lines, err := src.poll(context.Background(), t0.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	usage := linesFor(lines, "ext_power_usage")
	if len(usage) != 1 || !strings.Contains(usage[0], "exported_wh=16,") {
		t.Errorf("usage lines = %v, want one with 16 Wh", usage)
	}
	if n := len(linesFor(lines, "wall_connector_stats")); n != 0 {
		t.Errorf("stats written again after 5 s; they are read about once a minute")
	}
	lines, _ = src.poll(context.Background(), t0.Add(61*time.Second))
	if n := len(linesFor(lines, "wall_connector_stats")); n != 1 {
		t.Errorf("stats lines after a minute = %d, want 1", n)
	}
}

func TestWallConnectorSource_ConfigIDAndNameOverrideDefaults(t *testing.T) {
	_, src := newTestSource(t, ExtSourceConfig{ID: "garage-charger", Name: "Garage"})
	lines, err := src.poll(context.Background(), t0)
	if err != nil {
		t.Fatal(err)
	}
	circ := linesFor(lines, "ext_circuits")
	if len(circ) != 1 || !strings.Contains(circ[0], "circuit_id=garage-charger,device_id=TESTSERIAL0001,name=Garage,") {
		t.Errorf("ext_circuits = %v, want the configured id and name with the real serial as device_id", circ)
	}
}

// If the address starts answering with a different serial (the IP now reaches
// another charger), the source must stop writing rather than put that device's
// readings into this circuit's history — and stay stopped until restarted.
func TestWallConnectorSource_HaltsWhenTheSerialChanges(t *testing.T) {
	f, src := newTestSource(t, ExtSourceConfig{})
	if _, err := src.poll(context.Background(), t0); err != nil {
		t.Fatal(err)
	}
	original := f.bodies["/api/1/version"]
	f.bodies["/api/1/version"] = strings.Replace(original, "TESTSERIAL0001", "TESTSERIAL0002", 1)

	lines, err := src.poll(context.Background(), t0.Add(5*time.Second))
	if err == nil || !strings.Contains(err.Error(), "TESTSERIAL0002") || len(lines) != 0 {
		t.Errorf("poll after serial change: lines=%d err=%v, want no lines and an error naming the new serial", len(lines), err)
	}
	f.bodies["/api/1/version"] = original
	if lines, err := src.poll(context.Background(), t0.Add(10*time.Second)); err == nil || len(lines) != 0 {
		t.Errorf("source resumed after the serial changed back; it must stay stopped until restarted")
	}
}

func TestWallConnectorSource_UnreachableChargerWritesNothing(t *testing.T) {
	f, src := newTestSource(t, ExtSourceConfig{})
	f.status["/api/1/vitals"] = http.StatusServiceUnavailable
	lines, err := src.poll(context.Background(), t0)
	if err == nil || len(lines) != 0 {
		t.Errorf("poll with vitals down: lines=%d err=%v, want no lines and an error", len(lines), err)
	}
}

func TestWallConnectorSource_IdleChargerWritesZeroNotNegativeZero(t *testing.T) {
	f, src := newTestSource(t, ExtSourceConfig{})
	f.bodies["/api/1/vitals"] = strings.Replace(f.bodies["/api/1/vitals"], `"vehicle_current_a": 47.6`, `"vehicle_current_a": 0.0`, 1)
	lines, err := src.poll(context.Background(), t0)
	if err != nil {
		t.Fatal(err)
	}
	circ := linesFor(lines, "ext_circuits")
	if len(circ) != 1 || !strings.Contains(circ[0], " active_power=0,") {
		t.Errorf("idle charger line = %v, want active_power=0", circ)
	}
}

// Lifetime counters and Wi-Fi are extras: if a firmware drops /wifi_status, or
// weak Wi-Fi times the minutely reads out, live power and energy must still be
// written, and the stats retried a minute later rather than every poll.
func TestWallConnectorSource_StatsFailureStillWritesPowerAndEnergy(t *testing.T) {
	f, src := newTestSource(t, ExtSourceConfig{})
	f.status["/api/1/wifi_status"] = http.StatusNotFound

	lines, err := src.poll(context.Background(), t0)
	if err != nil {
		t.Fatalf("poll failed because the stats read failed: %v", err)
	}
	if len(linesFor(lines, "ext_circuits")) != 1 || len(linesFor(lines, "wall_connector_vitals")) != 1 {
		t.Errorf("lines = %v, want the circuit and vitals rows despite the stats failure", lines)
	}
	if n := len(linesFor(lines, "wall_connector_stats")); n != 0 {
		t.Errorf("stats rows = %d, want none when the read failed", n)
	}

	f.status["/api/1/wifi_status"] = 0
	lines, _ = src.poll(context.Background(), t0.Add(5*time.Second))
	if n := len(linesFor(lines, "wall_connector_stats")); n != 0 {
		t.Errorf("stats retried after 5 s; a failed read waits for the next minute")
	}
	lines, _ = src.poll(context.Background(), t0.Add(61*time.Second))
	if n := len(linesFor(lines, "wall_connector_stats")); n != 1 {
		t.Errorf("stats rows a minute later = %d, want 1", n)
	}
}

func TestWallConnectorSource_SessionClockResetMarksNewSession(t *testing.T) {
	f, src := newTestSource(t, ExtSourceConfig{})
	set := func(sessionS, wh string) {
		b := loadFixtureText(t, "vitals")
		b = strings.Replace(b, `"session_s": 1820`, `"session_s": `+sessionS, 1)
		f.bodies["/api/1/vitals"] = strings.Replace(b, `"session_energy_wh": 5612.5`, `"session_energy_wh": `+wh, 1)
	}
	set("1820", "300")
	if _, err := src.poll(context.Background(), t0); err != nil {
		t.Fatal(err)
	}
	set("200", "700") // a new session that already passed the old one's 300 Wh
	lines, err := src.poll(context.Background(), t0.Add(4*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	usage := linesFor(lines, "ext_power_usage")
	if len(usage) != 1 || !strings.Contains(usage[0], "exported_wh=700,") {
		t.Errorf("usage = %v, want 700 Wh (the whole new session)", usage)
	}
}

func loadFixtureText(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/wallconnector_" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Two sources that resolve to the same circuit id (one's id: equals the
// other's derived tesla-wc-<serial>, or one charger behind two addresses) would
// write the same circuit twice and double its energy. The second one to claim
// the id stops.
func TestWallConnectorSource_HaltsWhenAnotherSourceOwnsTheCircuitID(t *testing.T) {
	_, srvA := newFakeWallConnector(t)
	_, srvB := newFakeWallConnector(t) // same serial behind a second address
	claims := newExtIDClaims()
	mk := func(srv *httptest.Server, id string) *wallConnectorSource {
		cfg := ExtSourceConfig{Type: "tesla-wall-connector", Address: strings.TrimPrefix(srv.URL, "http://"), ID: id}
		if err := cfg.resolve(); err != nil {
			t.Fatal(err)
		}
		return newWallConnectorSource(cfg, quietLogger(), claims)
	}
	first, second := mk(srvA, ""), mk(srvB, "tesla-wc-"+testSerial)
	if _, err := first.poll(context.Background(), t0); err != nil {
		t.Fatal(err)
	}
	lines, err := second.poll(context.Background(), t0)
	if !errors.Is(err, errSourceHalted) || !strings.Contains(err.Error(), "tesla-wc-"+testSerial) || len(lines) != 0 {
		t.Errorf("second source: lines=%d err=%v, want it halted naming the shared id", len(lines), err)
	}
}

const testSerial = "TESTSERIAL0001"

// A firmware that renames grid_v, vehicle_current_a or session_energy_wh stops
// the circuit/energy rows without any type error, so it must at least be said,
// once, rather than every poll.
func TestWallConnectorSource_WarnsOnceWhenAKeyFieldIsMissing(t *testing.T) {
	f, src := newTestSource(t, ExtSourceConfig{})
	var logs strings.Builder
	src.logger = slog.New(slog.NewTextHandler(&logs, nil))
	f.bodies["/api/1/vitals"] = strings.Replace(loadFixtureText(t, "vitals"), `"grid_v"`, `"grid_volts"`, 1)

	for i := 0; i < 3; i++ {
		lines, err := src.poll(context.Background(), t0.Add(time.Duration(i)*5*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if n := len(linesFor(lines, "ext_circuits")); n != 0 {
			t.Errorf("ext_circuits written without grid_v")
		}
	}
	if n := strings.Count(logs.String(), "grid_v"); n != 1 {
		t.Errorf("warnings naming grid_v = %d, want exactly 1:\n%s", n, logs.String())
	}
}

// If the session clock resets on unplug while the energy counter keeps the
// last session's total, that total must not be counted again: a reset is only
// believed when the energy shown could have been delivered in the new
// session's time.
func TestWallConnectorSource_SessionClockResetWithRetainedEnergyIsNotRecounted(t *testing.T) {
	f, src := newTestSource(t, ExtSourceConfig{}) // no breaker rating: 100 kW ceiling
	set := func(sessionS, wh string) {
		b := loadFixtureText(t, "vitals")
		b = strings.Replace(b, `"session_s": 1820`, `"session_s": `+sessionS, 1)
		f.bodies["/api/1/vitals"] = strings.Replace(b, `"session_energy_wh": 5612.5`, `"session_energy_wh": `+wh, 1)
	}
	set("1820", "5612.5")
	if _, err := src.poll(context.Background(), t0); err != nil {
		t.Fatal(err)
	}
	set("0", "5612.5") // unplugged: clock reset, total retained
	lines, err := src.poll(context.Background(), t0.Add(4*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if usage := linesFor(lines, "ext_power_usage"); len(usage) != 0 {
		t.Errorf("retained session total counted again: %v", usage)
	}
}
