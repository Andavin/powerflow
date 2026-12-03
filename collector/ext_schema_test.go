package main

import (
	"strings"
	"testing"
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
