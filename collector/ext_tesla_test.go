package main

import (
	"context"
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
