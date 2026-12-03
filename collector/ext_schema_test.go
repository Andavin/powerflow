package main

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestExtTableDDL_CreatesGenericTablesWithExplicitTypes(t *testing.T) {
	all := strings.Join(extTableDDL(), "\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS ext_circuits (source SYMBOL, device_id SYMBOL, circuit_id SYMBOL, name SYMBOL, ts TIMESTAMP) timestamp(ts) PARTITION BY DAY WAL DEDUP UPSERT KEYS(ts, circuit_id)",
		"CREATE TABLE IF NOT EXISTS ext_power_usage (source SYMBOL, device_id SYMBOL, node_id SYMBOL, node_type SYMBOL, name SYMBOL, ts TIMESTAMP) timestamp(ts) PARTITION BY DAY WAL DEDUP UPSERT KEYS(ts, node_id)",
		"ALTER TABLE ext_circuits ADD COLUMN IF NOT EXISTS active_power DOUBLE",
		"ALTER TABLE ext_circuits ADD COLUMN IF NOT EXISTS breaker_rating LONG",
		"ALTER TABLE ext_power_usage ADD COLUMN IF NOT EXISTS exported_wh DOUBLE",
		"ALTER TABLE ext_power_usage ADD COLUMN IF NOT EXISTS period DOUBLE",
		"CREATE TABLE IF NOT EXISTS wall_connector_vitals (device_id SYMBOL, ts TIMESTAMP) timestamp(ts) PARTITION BY DAY WAL DEDUP UPSERT KEYS(ts, device_id)",
		"ALTER TABLE wall_connector_vitals ADD COLUMN IF NOT EXISTS vehicle_connected BOOLEAN",
		"ALTER TABLE wall_connector_vitals ADD COLUMN IF NOT EXISTS evse_state LONG",
		"ALTER TABLE wall_connector_vitals ADD COLUMN IF NOT EXISTS current_alerts VARCHAR",
		"ALTER TABLE wall_connector_stats ADD COLUMN IF NOT EXISTS energy_wh LONG",
		"ALTER TABLE wall_connector_stats ADD COLUMN IF NOT EXISTS firmware_version VARCHAR",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing DDL:\n  %s", want)
		}
	}
	// The ext collector must never create or alter a SPAN table.
	for _, span := range []string{" circuits ", " power_usage ", " power_flows "} {
		if strings.Contains(all, "TABLE"+span) || strings.Contains(all, "EXISTS"+span) {
			t.Errorf("ext DDL touches SPAN table%s", span)
		}
	}
}

var testCharger = extCircuit{
	source: "tesla-wall-connector", deviceID: "E4A25004000068",
	circuitID: "tesla-wc-E4A25004000068", name: "Tesla Wall Connector", breakerRating: 60,
}

func TestBuildExtCircuitLine_MirrorsSPANCircuitConventions(t *testing.T) {
	line := buildExtCircuitLine(testCharger, extCircuitReading{
		activePower: -11504.92, current: 47.6, voltage: 241.7, exportedEnergy: 20768, hasEnergy: true,
	}, t0)
	want := `ext_circuits,circuit_id=tesla-wc-E4A25004000068,device_id=E4A25004000068,name=Tesla\ Wall\ Connector,source=tesla-wall-connector ` +
		`active_power=-11504.92,current=47.6,voltage=241.7,breaker_rating=60i,imported_energy=0,exported_energy=20768 ` + nanos(t0) + "\n"
	if line != want {
		t.Errorf("line:\n got %s\nwant %s", line, want)
	}

	noEnergy := buildExtCircuitLine(extCircuit{source: "s", deviceID: "d", circuitID: "c", name: "n"}, extCircuitReading{}, t0)
	if strings.Contains(noEnergy, "energy") || strings.Contains(noEnergy, "breaker_rating") {
		t.Errorf("unknown energy and breaker rating must be omitted, not written as 0: %s", noEnergy)
	}
}

func TestBuildExtUsageLine_RecordsConsumptionAsExported(t *testing.T) {
	line := buildExtUsageLine(testCharger, extEnergyDelta{wh: 16, periodMs: 5003, avgW: 11513.09}, t0)
	want := `ext_power_usage,device_id=E4A25004000068,name=Tesla\ Wall\ Connector,node_id=tesla-wc-E4A25004000068,node_type=circuit,source=tesla-wall-connector ` +
		`imported_wh=0,exported_wh=16,period=5003,avg_import_w=0,avg_export_w=11513.09 ` + nanos(t0) + "\n"
	if line != want {
		t.Errorf("line:\n got %s\nwant %s", line, want)
	}
}

func nanos(ts time.Time) string { return strconv.FormatInt(ts.UnixNano(), 10) }
