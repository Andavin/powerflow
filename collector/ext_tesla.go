package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ---------------------------------------------------------------------------
// Tesla Wall Connector (Gen 3) — local HTTP API, no authentication
// ---------------------------------------------------------------------------
//
//	/api/1/version      serial number, firmware, part number
//	/api/1/vitals       live state: currents, voltages, temperatures, session
//	/api/1/lifetime     lifetime counters (energy, charge starts, ...)
//	/api/1/wifi_status  Wi-Fi signal
//
// Firmware updates add and rename fields without notice (26.34 added fields to
// /version and replaced relay_coil_v with relay_k1_v/relay_k2_v), so responses
// are read as generic JSON and only known fields are used.

// wallConnectorHTTP bounds every request: the charger is on Wi-Fi and a hung
// request must not stall the poll loop past the next interval.
var wallConnectorHTTP = &http.Client{Timeout: 4 * time.Second}

type wallConnectorClient struct {
	base string // http://<address>/api/1/
}

func newWallConnectorClient(address string) *wallConnectorClient {
	return &wallConnectorClient{base: "http://" + address + "/api/1/"}
}

// get fetches one API endpoint as a generic JSON object.
func (c *wallConnectorClient) get(ctx context.Context, endpoint string) (map[string]interface{}, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := wallConnectorHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wall connector %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wall connector %s: HTTP %d", endpoint, resp.StatusCode)
	}
	var out map[string]interface{}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("wall connector %s: decode: %w", endpoint, err)
	}
	return out, nil
}

// wallConnectorVersion is the identity part of /api/1/version.
type wallConnectorVersion struct {
	Serial   string
	Firmware string
}

func (c *wallConnectorClient) version(ctx context.Context) (wallConnectorVersion, error) {
	m, err := c.get(ctx, "version")
	if err != nil {
		return wallConnectorVersion{}, err
	}
	v := wallConnectorVersion{Serial: coerceString(m["serial_number"]), Firmware: coerceString(m["firmware_version"])}
	if m["serial_number"] == nil || v.Serial == "" {
		return wallConnectorVersion{}, fmt.Errorf("wall connector version: no serial_number in response")
	}
	return v, nil
}
