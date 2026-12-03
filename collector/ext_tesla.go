package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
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

// wallConnectorVitalsFields are the /vitals fields kept in wall_connector_vitals.
var wallConnectorVitalsFields = []jsonField{
	{"vehicle_connected", "vehicle_connected", qBoolean},
	{"contactor_closed", "contactor_closed", qBoolean},
	{"evse_state", "evse_state", qLong},
	{"config_status", "config_status", qLong},
	{"session_s", "session_s", qLong},
	{"session_energy_wh", "session_energy_wh", qDouble},
	{"grid_v", "grid_v", qDouble},
	{"grid_hz", "grid_hz", qDouble},
	{"vehicle_current_a", "vehicle_current_a", qDouble},
	{"currentA_a", "current_a", qDouble},
	{"currentB_a", "current_b", qDouble},
	{"currentC_a", "current_c", qDouble},
	{"currentN_a", "current_n", qDouble},
	{"voltageA_v", "voltage_a", qDouble},
	{"voltageB_v", "voltage_b", qDouble},
	{"voltageC_v", "voltage_c", qDouble},
	{"pcba_temp_c", "pcba_temp_c", qDouble},
	{"handle_temp_c", "handle_temp_c", qDouble},
	{"mcu_temp_c", "mcu_temp_c", qDouble},
	{"pilot_high_v", "pilot_high_v", qDouble},
	{"pilot_low_v", "pilot_low_v", qDouble},
	{"prox_v", "prox_v", qDouble},
	{"uptime_s", "uptime_s", qLong},
	{"current_alerts", "current_alerts", qString},
	{"evse_not_ready_reasons", "evse_not_ready_reasons", qString},
}

// wallConnectorStatsFields are the /lifetime, /wifi_status and /version fields
// kept in wall_connector_stats (written about once a minute).
var wallConnectorStatsFields = []jsonField{
	{"energy_wh", "energy_wh", qLong},
	{"charge_starts", "charge_starts", qLong},
	{"charging_time_s", "charging_time_s", qLong},
	{"contactor_cycles", "contactor_cycles", qLong},
	{"contactor_cycles_loaded", "contactor_cycles_loaded", qLong},
	{"connector_cycles", "connector_cycles", qLong},
	{"alert_count", "alert_count", qLong},
	{"thermal_foldbacks", "thermal_foldbacks", qLong},
	{"avg_startup_temp", "avg_startup_temp", qDouble},
	{"uptime_s", "uptime_s", qLong},
	{"wifi_signal_strength", "wifi_signal_strength", qLong},
	{"wifi_rssi", "wifi_rssi", qLong},
	{"wifi_snr", "wifi_snr", qLong},
	{"wifi_connected", "wifi_connected", qBoolean},
	{"internet", "internet", qBoolean},
	{"firmware_version", "firmware_version", qString},
}

// wallConnectorStatsEvery is how often lifetime counters and Wi-Fi are read;
// they change slowly, so they are not fetched on every poll.
const wallConnectorStatsEvery = time.Minute

// wallConnectorSource reads one Wall Connector as one extra circuit.
type wallConnectorSource struct {
	cfg     ExtSourceConfig
	logger  *slog.Logger
	ids     *extIDClaims
	client  *wallConnectorClient
	circuit extCircuit // set once the serial is known
	energy  *sessionEnergyCounter

	serial        string // seen on the first successful poll
	halted        error  // set when the serial changes; never cleared
	lastStats     time.Time
	sessionS      float64 // session clock at the last reading, to spot a new session
	hasSessionS   bool
	lifetimeWh    float64
	hasLifetime   bool
	warnedMissing map[string]bool // key fields already reported missing
}

func newWallConnectorSource(cfg ExtSourceConfig, logger *slog.Logger, ids *extIDClaims) *wallConnectorSource {
	if logger == nil {
		logger = slog.Default()
	}
	logger = logger.With("source", cfg.Type, "address", cfg.Address)
	return &wallConnectorSource{
		cfg:    cfg,
		logger: logger,
		ids:    ids,
		client: newWallConnectorClient(cfg.Address),
		energy: newSessionEnergyCounter(cfg.BreakerRating, logger),
	}
}

func (s *wallConnectorSource) describe() string {
	return s.cfg.Type + " at " + s.cfg.Address
}

// poll reads the charger once. The serial is checked on every poll, so readings
// are never written under the wrong circuit; lifetime counters and Wi-Fi are
// read about once a minute. On any error nothing from this poll is written.
func (s *wallConnectorSource) poll(ctx context.Context, now time.Time) ([]extLine, error) {
	if s.halted != nil {
		return nil, s.halted
	}
	ver, err := s.client.version(ctx)
	if err != nil {
		return nil, err
	}
	if s.serial == "" {
		if err := s.identify(ver.Serial); err != nil {
			s.halted = err
			return nil, err
		}
	} else if ver.Serial != s.serial {
		s.halted = fmt.Errorf("%w: %s now reports serial %s, not %s: stopped writing so another device's readings "+
			"never land in this circuit's history. Fix the address (or the id) in the config and restart",
			errSourceHalted, s.describe(), ver.Serial, s.serial)
		return nil, s.halted
	}

	vitals, err := s.client.get(ctx, "vitals")
	if err != nil {
		return nil, err
	}

	var lines []extLine
	if s.lastStats.IsZero() || now.Sub(s.lastStats) >= wallConnectorStatsEvery {
		// Stats are extras: a failed read is logged and retried next minute,
		// never allowed to cost the live power and energy rows.
		s.lastStats = now
		if stats, err := s.readStats(ctx, ver); err != nil {
			s.logger.Warn("lifetime/Wi-Fi stats read failed; retrying in a minute", "error", err)
		} else {
			lines = append(lines, extLine{"wall_connector_stats",
				buildFieldsLine("wall_connector_stats", map[string]string{"device_id": s.serial}, wallConnectorStatsFields, stats, now)})
		}
	}

	lines = append(lines, extLine{"wall_connector_vitals",
		buildFieldsLine("wall_connector_vitals", map[string]string{"device_id": s.serial}, wallConnectorVitalsFields, vitals, now)})

	volts, okV := s.keyFloat(vitals, "grid_v")
	amps, okA := s.keyFloat(vitals, "vehicle_current_a")
	if okV && okA {
		lines = append(lines, extLine{"ext_circuits", buildExtCircuitLine(s.circuit, extCircuitReading{
			// The charger reports no watts; an EV charger's power factor is ~1.
			activePower:    consumedWatts(volts, amps),
			current:        amps,
			voltage:        volts,
			exportedEnergy: s.lifetimeWh,
			hasEnergy:      s.hasLifetime,
		}, now)})
	}
	if wh, ok := s.keyFloat(vitals, "session_energy_wh"); ok {
		sessS, hasS := vitals["session_s"].(float64)
		// A session clock that went backwards marks a new session, but only if
		// the energy shown could have been delivered in the new session's time:
		// a clock reset on unplug with the old total retained must not recount it.
		newSession := hasS && s.hasSessionS && sessS < s.sessionS && s.energy.plausibleSince(wh, sessS)
		if hasS {
			s.sessionS, s.hasSessionS = sessS, true
		}
		if d, ok := s.energy.observeSession(wh, now, newSession); ok {
			lines = append(lines, extLine{"ext_power_usage", buildExtUsageLine(s.circuit, d, now)})
		}
	}
	return lines, nil
}

// keyFloat reads a /vitals field the circuit or energy rows depend on. A
// firmware that renames or retypes one stops those rows silently otherwise, so
// it is reported (once per field).
func (s *wallConnectorSource) keyFloat(vitals map[string]interface{}, key string) (float64, bool) {
	v, ok := vitals[key].(float64)
	if !ok && !s.warnedMissing[key] {
		if s.warnedMissing == nil {
			s.warnedMissing = map[string]bool{}
		}
		s.warnedMissing[key] = true
		s.logger.Warn("charger no longer reports a field the circuit rows need (firmware change?); those rows stop until the module is updated",
			"field", key, "value", vitals[key])
	}
	return v, ok
}

// identify fixes the circuit's identity from the first serial seen, and claims
// the circuit id so no other source can write it.
func (s *wallConnectorSource) identify(serial string) error {
	s.serial = serial
	id := s.cfg.ID
	if id == "" {
		id = "tesla-wc-" + serial
	}
	name := s.cfg.Name
	if name == "" {
		name = "Tesla Wall Connector"
	}
	if err := s.ids.claim(id, s.describe()); err != nil {
		return err
	}
	s.circuit = extCircuit{
		source: s.cfg.Type, deviceID: serial, circuitID: id, name: name, breakerRating: s.cfg.BreakerRating,
	}
	return nil
}

// readStats merges /lifetime, /wifi_status and the firmware version into one
// row's worth of fields, and remembers the lifetime energy counter.
func (s *wallConnectorSource) readStats(ctx context.Context, ver wallConnectorVersion) (map[string]interface{}, error) {
	stats, err := s.client.get(ctx, "lifetime")
	if err != nil {
		return nil, err
	}
	wifi, err := s.client.get(ctx, "wifi_status")
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"wifi_signal_strength", "wifi_rssi", "wifi_snr", "wifi_connected", "internet"} {
		if v, ok := wifi[k]; ok {
			stats[k] = v
		}
	}
	stats["firmware_version"] = ver.Firmware
	if wh, ok := stats["energy_wh"].(float64); ok {
		s.lifetimeWh, s.hasLifetime = wh, true
	}
	return stats, nil
}

// consumedWatts is a load's power in SPAN's sign convention (negative while
// consuming), rounded to 0.01 W. An idle load is 0, not -0.
func consumedWatts(volts, amps float64) float64 {
	w := math.Round(volts*amps*100) / 100
	if w == 0 {
		return 0
	}
	return -w
}
