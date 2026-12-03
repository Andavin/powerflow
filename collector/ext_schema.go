package main

import (
	"fmt"
	"strings"
)

// extCol is one typed column of an ext table.
type extCol struct {
	name string
	typ  qType
}

// extTable describes a table the ext collector owns. Every column is created
// with an explicit type at startup, so no first sample can lock a wrong type.
type extTable struct {
	name    string
	symbols []string // SYMBOL columns, written as ILP tags
	dedup   []string // DEDUP keys besides ts
	cols    []extCol
}

// extTables are the generic tables every source writes (mirroring circuits and
// power_usage so the dashboard can union them) plus each module's own detail
// tables. None of them is a SPAN table.
var extTables = []extTable{
	{
		name:    "ext_circuits",
		symbols: []string{"source", "device_id", "circuit_id", "name"},
		dedup:   []string{"circuit_id"},
		cols: []extCol{
			// As SPAN: active_power is negative while the circuit consumes, and a
			// load's consumption counts as exported_energy (lifetime Wh).
			{"active_power", qDouble},
			{"current", qDouble},
			{"voltage", qDouble},
			{"imported_energy", qDouble},
			{"exported_energy", qDouble},
			{"breaker_rating", qLong},
		},
	},
	{
		name:    "ext_power_usage",
		symbols: []string{"source", "device_id", "node_id", "node_type", "name"},
		dedup:   []string{"node_id"},
		cols: []extCol{
			{"imported_wh", qDouble},
			{"exported_wh", qDouble},
			{"period", qDouble},
			{"avg_import_w", qDouble},
			{"avg_export_w", qDouble},
		},
	},
	{
		name:    "wall_connector_vitals",
		symbols: []string{"device_id"},
		dedup:   []string{"device_id"},
		cols:    fieldCols(wallConnectorVitalsFields),
	},
	{
		name:    "wall_connector_stats",
		symbols: []string{"device_id"},
		dedup:   []string{"device_id"},
		cols:    fieldCols(wallConnectorStatsFields),
	},
}

// extTableDDL returns the idempotent statements that create the ext tables and
// make sure every column exists with its type.
func extTableDDL() []string {
	var stmts []string
	for _, t := range extTables {
		var defs []string
		for _, s := range t.symbols {
			defs = append(defs, s+" SYMBOL")
		}
		defs = append(defs, "ts TIMESTAMP")
		stmts = append(stmts, fmt.Sprintf(
			"CREATE TABLE IF NOT EXISTS %s (%s) timestamp(ts) PARTITION BY DAY WAL DEDUP UPSERT KEYS(ts, %s)",
			t.name, strings.Join(defs, ", "), strings.Join(t.dedup, ", ")))
		for _, c := range t.cols {
			stmts = append(stmts, fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s %s", t.name, c.name, c.typ.qddl()))
		}
	}
	return stmts
}

// jsonField maps a device JSON field to a typed column.
type jsonField struct {
	json string
	col  string
	typ  qType
}

func fieldCols(fields []jsonField) []extCol {
	cols := make([]extCol, len(fields))
	for i, f := range fields {
		cols[i] = extCol{f.col, f.typ}
	}
	return cols
}
