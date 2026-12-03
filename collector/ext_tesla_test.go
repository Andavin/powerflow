package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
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
	if v.Serial != "E4A25004000068" || v.Firmware != "26.34.0+g1a5f79be65b2b4" {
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

	line := buildFieldsLine("wall_connector_vitals", map[string]string{"device_id": "E4A25004000068"},
		wallConnectorVitalsFields, m, t0)

	if !strings.HasPrefix(line, "wall_connector_vitals,device_id=E4A25004000068 ") {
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
