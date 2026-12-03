package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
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

// buildFieldsLine builds an ILP line for a detail table from a device's JSON:
// each listed field is written with its column type. A field that is missing,
// or whose value does not fit the type (a firmware changed it), is skipped
// rather than sent as a type the column would reject. Unlisted fields are
// ignored. Arrays and objects are stored as their JSON text.
func buildFieldsLine(table string, tags map[string]string, fields []jsonField, m map[string]interface{}, ts time.Time) string {
	line := newILP(table)
	for _, k := range sortedKeys(tags) {
		line.tag(k, tags[k])
	}
	for _, f := range fields {
		v, ok := m[f.json]
		if !ok || v == nil {
			continue
		}
		switch f.typ {
		case qDouble:
			if x, ok := v.(float64); ok {
				line.floatF(f.col, x)
			}
		case qLong:
			if x, ok := v.(float64); ok && x == math.Trunc(x) {
				line.intF(f.col, int64(x))
			}
		case qBoolean:
			if x, ok := v.(bool); ok {
				line.boolF(f.col, x)
			}
		case qString:
			switch x := v.(type) {
			case string:
				line.strF(f.col, x)
			case []interface{}, map[string]interface{}:
				if b, err := json.Marshal(x); err == nil {
					line.strF(f.col, string(b))
				}
			}
		}
	}
	return line.at(ts)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// extCircuit identifies one extra circuit. circuitID is stable and unique
// across SPAN and extra circuits (prefixed by source).
type extCircuit struct {
	source        string
	deviceID      string // the device's own serial
	circuitID     string
	name          string
	breakerRating int // amps; 0 = unknown
}

// extCircuitReading is one instantaneous reading of an extra circuit.
type extCircuitReading struct {
	activePower    float64 // W, negative while consuming (SPAN convention)
	current        float64 // A
	voltage        float64 // V
	exportedEnergy float64 // lifetime Wh delivered to the load
	hasEnergy      bool
}

func (c extCircuit) tags(idKey string) map[string]string {
	return map[string]string{
		"source": c.source, "device_id": c.deviceID, idKey: c.circuitID, "name": c.name,
	}
}

// buildExtCircuitLine builds an ext_circuits row. Unknown values (no breaker
// rating, no energy counter yet) are omitted rather than written as zero.
func buildExtCircuitLine(c extCircuit, r extCircuitReading, ts time.Time) string {
	line := newILP("ext_circuits")
	tags := c.tags("circuit_id")
	for _, k := range sortedKeys(tags) {
		line.tag(k, tags[k])
	}
	line.floatF("active_power", r.activePower)
	line.floatF("current", r.current)
	line.floatF("voltage", r.voltage)
	if c.breakerRating > 0 {
		line.intF("breaker_rating", int64(c.breakerRating))
	}
	if r.hasEnergy {
		line.floatF("imported_energy", 0)
		line.floatF("exported_energy", r.exportedEnergy)
	}
	return line.at(ts)
}

// buildExtUsageLine builds an ext_power_usage row. As in SPAN's power_usage, a
// load's consumption is its exported energy.
func buildExtUsageLine(c extCircuit, d extEnergyDelta, ts time.Time) string {
	line := newILP("ext_power_usage")
	tags := c.tags("node_id")
	tags["node_type"] = "circuit"
	for _, k := range sortedKeys(tags) {
		line.tag(k, tags[k])
	}
	line.floatF("imported_wh", 0)
	line.floatF("exported_wh", d.wh)
	line.floatF("period", d.periodMs)
	line.floatF("avg_import_w", 0)
	line.floatF("avg_export_w", d.avgW)
	return line.at(ts)
}

// extLine is one built ILP line and the (base) table it writes to.
type extLine struct {
	table string
	line  string
}

// extColumnMismatches compares live QuestDB column types (from table_columns)
// with the ext tables' definitions. Columns not yet in QuestDB are fine: the
// DDL creates them.
func extColumnMismatches(liveByTable map[string]map[string]string) []columnTypeMismatch {
	var out []columnTypeMismatch
	for _, t := range extTables {
		live := liveByTable[t.name]
		want := map[string]string{}
		for _, s := range t.symbols {
			want[s] = "SYMBOL"
		}
		for _, c := range t.cols {
			want[c.name] = c.typ.qddl()
		}
		names := make([]string, 0, len(want))
		for n := range want {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if got, ok := live[n]; ok && !sameColumnType(got, want[n]) {
				out = append(out, columnTypeMismatch{Table: t.name, Column: n, Want: want[n], Got: strings.ToUpper(got)})
			}
		}
	}
	return out
}

// sameColumnType compares QuestDB type names. A legacy STRING column accepts
// the VARCHAR values ILP sends, so it counts as a match.
func sameColumnType(got, want string) bool {
	if strings.EqualFold(got, want) {
		return true
	}
	return strings.EqualFold(want, "VARCHAR") && strings.EqualFold(got, "STRING")
}
