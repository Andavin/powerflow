package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	replayFrom = time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC)
	replayTo   = time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	testSpan   = SpanConfig{TopicPrefix: "ebus/5", DeviceID: "dev-1"}
)

func at(hms string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, "2026-11-29T"+hms+"Z")
	if err != nil {
		panic(err)
	}
	return t
}

// coreDescription is a panel $description whose only node is core/voltage, so
// core becomes ready as soon as one voltage reading arrives.
func coreDescription(t *testing.T) []byte {
	return mustMarshal(t, DeviceDescription{Nodes: map[string]NodeSchema{
		"core": {Properties: map[string]PropertySchema{"voltage": {Datatype: "float"}}},
	}})
}

func feed(t *testing.T, r *replayer, recs ...logRecord) {
	t.Helper()
	for _, rec := range recs {
		if err := r.handle(rec); err != nil {
			t.Fatalf("handle %s: %v", rec.Topic, err)
		}
	}
	r.finish()
}

// The core promise: a replayed message produces the collector's row at the
// logged time (to the nanosecond), never at the wall-clock time of the replay.
func TestReplayer_WritesRowsAtTheLoggedTime(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil) // never contacted: nothing is sent here
	r := newReplayer(testSpan, qw, replayFrom, replayTo, 5*time.Second, testLogger())
	logged := at("13:24:47.123456")

	feed(t, r,
		logRecord{TS: at("13:24:46"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: logged, Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)

	out := qw.buf.String()
	if !strings.HasPrefix(out, "panel_core,") {
		t.Fatalf("expected a panel_core row, got:\n%s", out)
	}
	if want := fmt.Sprintf(" %d\n", logged.UnixNano()); !strings.HasSuffix(out, want) {
		t.Errorf("row not stamped at the logged time %v:\n%s", logged, out)
	}
}

// Only messages in [from, to) are replayed: one just before the window and one
// exactly at its end produce nothing.
func TestReplayer_OnlyReplaysTheHalfOpenWindow(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	r := newReplayer(testSpan, qw, replayFrom, replayTo, 5*time.Second, testLogger())

	feed(t, r,
		logRecord{TS: at("12:59:59"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("1")},
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:30:00"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("2")},
		logRecord{TS: at("14:00:00"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("3")},
	)

	lines := strings.Split(strings.TrimSpace(qw.buf.String()), "\n")
	if len(lines) != 1 || !strings.HasSuffix(lines[0], fmt.Sprintf(" %d", at("13:30:00").UnixNano())) {
		t.Errorf("want exactly one row, at 13:30:00; got:\n%s", qw.buf.String())
	}
}

// A window that starts mid-stream has no $description of its own (the panel
// only publishes it on connect). The latest one before the window is applied
// at its start, otherwise every in-window update would sit in the
// pre-description buffer and nothing would be written.
func TestReplayer_PrimesTheLatestDescriptionFromBeforeTheWindow(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	r := newReplayer(testSpan, qw, replayFrom, replayTo, 5*time.Second, testLogger())

	feed(t, r,
		logRecord{TS: at("12:00:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:10:00"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)

	out := qw.buf.String()
	if !strings.HasPrefix(out, "panel_core,") || !strings.HasSuffix(out, fmt.Sprintf(" %d\n", at("13:10:00").UnixNano())) {
		t.Errorf("want one panel_core row at 13:10:00; got:\n%s", out)
	}
}

// Energy deltas come from flush cycles that run every write interval. The
// replay runs that cadence in logged time, so two counter readings 5 s apart
// yield one power_usage row with a 5000 ms period at the second reading,
// exactly as the live collector would have written it.
func TestReplayer_RunsFlushCyclesInLoggedTimeForEnergyDeltas(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	r := newReplayer(testSpan, qw, replayFrom, replayTo, 5*time.Second, testLogger())
	lugDesc := mustMarshal(t, DeviceDescription{Nodes: map[string]NodeSchema{
		"lugs-upstream": {Properties: map[string]PropertySchema{
			"imported-energy": {Datatype: "float"}, "exported-energy": {Datatype: "float"},
		}},
	}})

	feed(t, r,
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: lugDesc},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/lugs-upstream/imported-energy", Payload: []byte("100.0")},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/lugs-upstream/exported-energy", Payload: []byte("0.0")},
		logRecord{TS: at("13:00:06"), Topic: "ebus/5/dev-1/lugs-upstream/imported-energy", Payload: []byte("103.0")},
	)

	var usage []string
	for _, l := range strings.Split(strings.TrimSpace(qw.buf.String()), "\n") {
		if strings.HasPrefix(l, "power_usage,") {
			usage = append(usage, l)
		}
	}
	if len(usage) != 1 {
		t.Fatalf("want 1 power_usage row, got %d:\n%s", len(usage), qw.buf.String())
	}
	if !strings.Contains(usage[0], "period=5000") || !strings.HasSuffix(usage[0], fmt.Sprintf(" %d", at("13:00:06").UnixNano())) {
		t.Errorf("want period=5000 stamped 13:00:06, got:\n%s", usage[0])
	}
}

// Replayed rows hold the same columns a live collector with the same config
// would write: with span.strict_schema on, undeclared properties are dropped.
func TestReplayer_HonorsStrictSchemaLikeTheLiveCollector(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	span := testSpan
	span.StrictSchema = true
	r := newReplayer(span, qw, replayFrom, replayTo, 5*time.Second, testLogger())

	feed(t, r,
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/mystery", Payload: []byte("9")},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)

	if out := qw.buf.String(); strings.Contains(out, "mystery") || !strings.Contains(out, "voltage=") {
		t.Errorf("strict schema should keep voltage and drop the undeclared property:\n%s", out)
	}
}

// With a table suffix, every row goes to the suffixed (staging) table, so a
// replay can be validated before anything reaches the production tables.
func TestQuestDBWriter_TableSuffixRenamesEveryTargetTable(t *testing.T) {
	qw := testWriter(t, "http://127.0.0.1:1", nil)
	qw.SetTableSuffix("_replay")
	ts := at("13:00:00")

	qw.WriteNodeUpdate("c1", map[string]interface{}{"active-power": 5.0}, ts, true, "circuit")
	qw.WriteEnergyDeltas([]EnergyDelta{{NodeID: "c1", NodeType: "circuit", Name: "Fridge", ExportedWh: 1, PeriodMs: 5000, Timestamp: ts}})

	lines := strings.Split(strings.TrimSpace(qw.buf.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "circuits_replay,") || !strings.HasPrefix(lines[1], "power_usage_replay,") {
		t.Errorf("rows not sent to suffixed tables:\n%s", qw.buf.String())
	}
}

// writeLog writes records as an mqttlog NDJSON file.
func writeLog(t *testing.T, path string, recs ...logRecord) {
	t.Helper()
	var b strings.Builder
	for _, r := range recs {
		line, err := json.Marshal(map[string]string{
			"ts": r.TS.Format(time.RFC3339Nano), "topic": r.Topic, "payload": string(r.Payload),
		})
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	writeTestFile(t, path, b.String())
}

// testReplayConfig is a collector config pointed at a fake QuestDB.
func testReplayConfig(t *testing.T, baseURL string) *Config {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	host, portStr, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portStr)
	cfg := &Config{Span: testSpan, QuestDB: QuestDBConfig{Host: host, HTTPPort: port, ILPPort: port}}
	cfg.QuestDB.parsed = 5 * time.Second
	return cfg
}

// coreVoltageLog is a log with a description and one in-window voltage reading.
func coreVoltageLog(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)
	return path
}

// Without --write the replay is a dry run: it reports what it would write per
// table and sends nothing to QuestDB.
func TestReplayLogs_DryRunCountsRowsAndSendsNothing(t *testing.T) {
	srv, sent := captureServer(t)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{coreVoltageLog(t)}}

	sum, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if sum.Rows["panel_core"] != 1 {
		t.Errorf("Rows = %v, want panel_core: 1", sum.Rows)
	}
	if body := sent(); body != "" {
		t.Errorf("dry run sent data:\n%s", body)
	}
}

// The panel only publishes $description when a client connects, so logs from
// a long connection may hold none. Without it, circuits and lugs are routed to
// unknown_topics with guessed types. The summary names every device that sent
// data in the window with no description before or inside it.
func TestReplayLogs_ReportsDevicesWithDataButNoDescription(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
		logRecord{TS: at("13:00:02"), Topic: "ebus/5/circuit-a/power/active-power", Payload: []byte("-40")},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}}

	sum, err := replayLogs(testReplayConfig(t, "http://127.0.0.1:1"), opts, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if want := []string{"circuit-a", "dev-1"}; !reflect.DeepEqual(sum.Undescribed, want) {
		t.Errorf("Undescribed = %v, want %v", sum.Undescribed, want)
	}
}

// A description from before the window (an earlier hour file, or the copy the
// logger writes at the top of each file) or from inside it is enough: neither
// device is reported.
func TestReplayLogs_DescriptionsBeforeOrInsideTheWindowCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("12:59:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
		logRecord{TS: at("13:00:02"), Topic: "ebus/5/circuit-a/$description", Payload: []byte(`{"type":"energy.ebus.device.circuit"}`)},
		logRecord{TS: at("13:00:03"), Topic: "ebus/5/circuit-a/power/active-power", Payload: []byte("-40")},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}}

	sum, err := replayLogs(testReplayConfig(t, "http://127.0.0.1:1"), opts, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if len(sum.Undescribed) != 0 {
		t.Errorf("Undescribed = %v, want none", sum.Undescribed)
	}
}

// A description that only arrives late in the window (a pre-0.2.0 logger's
// reconnect) is too late: until then every reading waits in the
// pre-description buffer and collapses into one row per node when it lands.
// The real 2026-11-29T08 file lost 57 minutes this way, so the device is
// reported even though a description eventually appears.
func TestReplayLogs_ReportsADescriptionThatArrivesLongAfterTheData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
		logRecord{TS: at("13:10:00"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.7")},
		logRecord{TS: at("13:30:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}}

	sum, err := replayLogs(testReplayConfig(t, "http://127.0.0.1:1"), opts, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if want := []string{"dev-1"}; !reflect.DeepEqual(sum.Undescribed, want) {
		t.Errorf("Undescribed = %v, want %v", sum.Undescribed, want)
	}
}

// On a logger reconnect the broker sends every retained message at once, and
// a device's values can land a few microseconds before its $description (22 µs
// in the real 2026-11-29T08 file). Nothing is lost in that case, so it isn't
// reported.
func TestReplayLogs_ToleratesDataJustAheadOfTheDescriptionInAReconnectBurst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	burst := at("13:00:01")
	writeLog(t, path,
		logRecord{TS: burst, Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
		logRecord{TS: burst.Add(22 * time.Microsecond), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:10"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.7")},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}}

	sum, err := replayLogs(testReplayConfig(t, "http://127.0.0.1:1"), opts, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if len(sum.Undescribed) != 0 {
		t.Errorf("Undescribed = %v, want none", sum.Undescribed)
	}
}

// Only topics the collector turns into rows count as data. A Homie broadcast,
// a command topic (<node>/<prop>/set) or a node attribute (<node>/$name) is
// dropped by the collector whatever the schema, so it must not trip the check.
func TestReplayLogs_IgnoresTopicsTheCollectorNeverWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/$broadcast/alert", Payload: []byte("x")},
		logRecord{TS: at("13:00:02"), Topic: "ebus/5/circuit-a/relay/state/set", Payload: []byte("OPEN")},
		logRecord{TS: at("13:00:03"), Topic: "ebus/5/circuit-b/relay/$name", Payload: []byte("Relay")},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}}

	sum, err := replayLogs(testReplayConfig(t, "http://127.0.0.1:1"), opts, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if len(sum.Undescribed) != 0 {
		t.Errorf("Undescribed = %v, want none", sum.Undescribed)
	}
}

// The write check uses the same window as the replay: a device that only
// sends data after --to is never replayed, so it doesn't block the write.
func TestReplayLogs_WriteCheckIgnoresDataAfterTheWindow(t *testing.T) {
	srv, _, _ := fakeQuestDB(t, fakeDB{})
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("12:59:30"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
		logRecord{TS: at("14:00:00"), Topic: "ebus/5/circuit-a/power/active-power", Payload: []byte("-40")},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}, Write: true}

	if _, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger()); err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
}

// Data from before --from is never replayed, so a device that only sent data
// then doesn't need a description and doesn't block the write.
func TestReplayLogs_WriteCheckIgnoresDataBeforeTheWindow(t *testing.T) {
	srv, _, _ := fakeQuestDB(t, fakeDB{})
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("12:59:00"), Topic: "ebus/5/circuit-a/power/active-power", Payload: []byte("-40")},
		logRecord{TS: at("12:59:30"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}, Write: true}

	if _, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger()); err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
}

// Rows misrouted for lack of a schema can't be deleted from QuestDB, so a
// write is refused up front, before any table is created or row sent, naming
// the devices and how to supply their descriptions.
func TestReplayLogs_WriteIsRefusedWhenDevicesHaveNoDescription(t *testing.T) {
	srv, writes, execs := fakeQuestDB(t, fakeDB{})
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}, Write: true, TableSuffix: "_replay"}

	_, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger())
	if err == nil || !strings.Contains(err.Error(), "dev-1") || !strings.Contains(err.Error(), "$description") {
		t.Fatalf("err = %v, want a refusal naming dev-1 and $description", err)
	}
	if len(writes()) != 0 || len(execs()) != 0 {
		t.Errorf("refused write still reached QuestDB: %d writes, %d queries", len(writes()), len(execs()))
	}
}

// With --write the rows are sent to QuestDB, still stamped with the logged time.
func TestReplayLogs_WriteSendsRowsAtTheLoggedTime(t *testing.T) {
	srv, writes, _ := fakeQuestDB(t, fakeDB{})
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{coreVoltageLog(t)}, Write: true}

	if _, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger()); err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	body := strings.Join(writes(), "")
	if !strings.HasPrefix(body, "panel_core,") || !strings.HasSuffix(body, fmt.Sprintf(" %d\n", at("13:00:01").UnixNano())) {
		t.Errorf("want the panel_core row sent at 13:00:01, got:\n%s", body)
	}
}

// A replay must never share a running collector's retry spool. With QuestDB
// unreachable it fails loudly (re-running is safe: DEDUP makes it idempotent)
// and must not create, let alone write, the spool_dir from the collector's
// config. The writer creates its spool dir on startup, so a replay that used
// the spool at all would leave it behind.
func TestReplayLogs_UnreachableQuestDBFailsWithoutTouchingTheSpool(t *testing.T) {
	srv, _ := captureServer(t)
	cfg := testReplayConfig(t, srv.URL)
	srv.Close() // nothing listening any more
	spoolDir := filepath.Join(t.TempDir(), "collector-spool")
	cfg.QuestDB.SpoolDir = spoolDir
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{coreVoltageLog(t)}, Write: true}

	if _, err := replayLogs(cfg, opts, nil, testLogger()); err == nil {
		t.Fatal("expected an error when QuestDB is unreachable")
	}
	if _, err := os.Stat(spoolDir); !os.IsNotExist(err) {
		t.Errorf("replay touched the collector's spool dir %s (stat err: %v)", spoolDir, err)
	}
}

// postalCodeRejecter is a fake QuestDB that rejects any write carrying
// panel_core.postal_code (STRING into a DOUBLE column) and accepts the rest.
func postalCodeRejecter(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	srv, writes, _ := fakeQuestDB(t, fakeDB{onWrite: func(body string) (int, string) {
		if strings.Contains(body, "postal_code") {
			return http.StatusBadRequest, castErrorBody
		}
		return http.StatusNoContent, ""
	}})
	return srv, writes
}

// postalCodeLog writes a log whose core node carries a postal code.
func postalCodeLog(t *testing.T) string {
	t.Helper()
	desc := mustMarshal(t, DeviceDescription{Nodes: map[string]NodeSchema{
		"core": {Properties: map[string]PropertySchema{"voltage": {Datatype: "float"}, "postal-code": {Datatype: "string"}}},
	}})
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: desc},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/postal-code", Payload: []byte("59937")},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
	)
	return path
}

func assertRePassDelivered(t *testing.T, sum replaySummary, bodies []string) {
	t.Helper()
	if len(bodies) != 2 {
		t.Fatalf("want the rejected send plus one re-pass, got %d requests", len(bodies))
	}
	if last := bodies[1]; !strings.HasPrefix(last, "panel_core,") || strings.Contains(last, "postal_code") {
		t.Errorf("re-pass should send the panel_core row without postal_code:\n%s", last)
	}
	if sum.Passes != 2 {
		t.Errorf("Passes = %d, want 2", sum.Passes)
	}
}

// When QuestDB rejects a column, the live writer quarantines it but loses that
// request's rows for the table. A replay can't accept the loss, so it runs
// again with the learned quarantine; DEDUP makes re-sending the rows that did
// commit harmless.
func TestReplayLogs_RePassesWithLearnedQuarantineWhenQuestDBRejectsAColumn(t *testing.T) {
	srv, bodies := postalCodeRejecter(t)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{postalCodeLog(t)}, Write: true}

	sum, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	assertRePassDelivered(t, sum, bodies())
}

// A healed rejection must not be judged again by a later drain that has
// nothing to send. Here a mid-pass send (the buffer passed sendBytes) is
// rejected for a column the quarantine learns, and the window's last record
// queues nothing, so the final drain is empty. The replay must re-pass and
// succeed, not fail on the earlier, already-healed rejection.
func TestReplayLogs_EmptyFinalDrainDoesNotRejudgeAHealedRejection(t *testing.T) {
	srv, bodies := postalCodeRejecter(t)
	desc := mustMarshal(t, DeviceDescription{Nodes: map[string]NodeSchema{
		"core": {Properties: map[string]PropertySchema{"voltage": {Datatype: "float"}, "postal-code": {Datatype: "string"}}},
	}})
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: desc},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/postal-code", Payload: []byte(strings.Repeat("5", sendBytes+1024))},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")},
		logRecord{TS: at("13:00:06"), Topic: "ebus/5/dev-1/$state", Payload: []byte("ready")},
	)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}, Write: true}

	sum, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v (requests: %d)", err, len(bodies()))
	}
	assertRePassDelivered(t, sum, bodies())
	if sum.Sent != 2 {
		t.Errorf("Sent = %d, want 2 (the rejected send and the re-pass)", sum.Sent)
	}
}

// stdin can only be read once, so a written replay from "-" keeps a copy of
// what it read; otherwise a re-pass would find stdin empty and the rejected
// rows would never be delivered.
func TestReplayLogs_RePassWorksWhenTheLogComesFromStdin(t *testing.T) {
	srv, bodies := postalCodeRejecter(t)
	logData, err := os.ReadFile(postalCodeLog(t))
	if err != nil {
		t.Fatal(err)
	}
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{"-"}, Write: true}

	sum, err := replayLogs(testReplayConfig(t, srv.URL), opts, strings.NewReader(string(logData)), testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	assertRePassDelivered(t, sum, bodies())
}

// A rejection QuestDB doesn't attribute to a column can't be healed by a
// quarantine; the live writer logs it and moves on, which in a replay would
// silently lose rows. The replay must fail and say what QuestDB said.
func TestReplayLogs_FailsOnARejectionNotAttributedToAColumn(t *testing.T) {
	srv, _, _ := fakeQuestDB(t, fakeDB{onWrite: func(string) (int, string) {
		return http.StatusBadRequest, `{"code":"invalid","message":"table is suspended"}`
	}})
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{coreVoltageLog(t)}, Write: true}

	_, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger())
	if err == nil || !strings.Contains(err.Error(), "table is suspended") {
		t.Fatalf("err = %v, want a failure carrying QuestDB's message", err)
	}
}

// lugEnergyLog writes a log with two upstream counter readings 5 s apart,
// which replays as one power_usage row.
func lugEnergyLog(t *testing.T) string {
	t.Helper()
	desc := mustMarshal(t, DeviceDescription{Nodes: map[string]NodeSchema{
		"lugs-upstream": {Properties: map[string]PropertySchema{
			"imported-energy": {Datatype: "float"}, "exported-energy": {Datatype: "float"},
		}},
	}})
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: desc},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/lugs-upstream/imported-energy", Payload: []byte("100.0")},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/lugs-upstream/exported-energy", Payload: []byte("0.0")},
		logRecord{TS: at("13:00:06"), Topic: "ebus/5/dev-1/lugs-upstream/imported-energy", Payload: []byte("103.0")},
	)
	return path
}

// powerUsageRejecter is a fake QuestDB that rejects every write carrying a
// power_usage row (a cast error on period) and accepts the rest.
func powerUsageRejecter(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	srv, writes, _ := fakeQuestDB(t, fakeDB{onWrite: func(body string) (int, string) {
		if strings.Contains(body, "power_usage") {
			return http.StatusBadRequest, `{"code":"invalid","message":"failed to parse line protocol:\nerrors encountered on line(s):\nerror in line 2: table: power_usage, column: period; cast error from protocol type: LONG to column type: SYMBOL","line":2,"errorId":"pu-1"}`
		}
		return http.StatusNoContent, ""
	}})
	return srv, writes
}

// Quarantining a column only helps tables whose rows drop quarantined
// columns. A rejection that keeps coming back after the quarantine has
// learned the column (here on power_usage, whose rows are always built in
// full) means those rows are never written, and the replay must fail rather
// than report them as replayed.
func TestReplayLogs_FailsWhenARejectionPersistsAfterQuarantine(t *testing.T) {
	srv, _ := powerUsageRejecter(t)
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{lugEnergyLog(t)}, Write: true}

	_, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger())
	if err == nil || !strings.Contains(err.Error(), "table: power_usage, column: period") {
		t.Fatalf("err = %v, want a failure carrying QuestDB's rejection of power_usage.period", err)
	}
}

// fakeDB configures fakeQuestDB.
type fakeDB struct {
	existing map[string]int                  // rows already in the window, per table
	ddl      map[string]string               // SHOW CREATE TABLE result per production table
	onWrite  func(body string) (int, string) // /write response; nil accepts everything
}

// fakeQuestDB answers /exec (count queries, SHOW CREATE TABLE, CREATE TABLE)
// and /write as db describes. It returns the /write bodies and the /exec
// queries it received.
func fakeQuestDB(t *testing.T, db fakeDB) (*httptest.Server, func() []string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var writes, execs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/exec" {
			q := r.URL.Query().Get("query")
			mu.Lock()
			execs = append(execs, q)
			mu.Unlock()
			switch {
			case strings.HasPrefix(q, "SHOW CREATE TABLE "):
				name := strings.TrimPrefix(q, "SHOW CREATE TABLE ")
				ddl, ok := db.ddl[name]
				if !ok {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(w, `{"query":%q,"error":"table does not exist [table=%s]","position":18}`, q, name)
					return
				}
				b, _ := json.Marshal(map[string]interface{}{"columns": []map[string]string{{"name": "ddl", "type": "VARCHAR"}}, "dataset": [][]string{{ddl}}, "count": 1})
				_, _ = w.Write(b)
			case strings.HasPrefix(q, "CREATE TABLE"):
				_, _ = w.Write([]byte(`{"ddl":"OK"}`))
			default:
				n := 0
				for table, rows := range db.existing {
					if strings.Contains(q, " "+table+" ") {
						n = rows
					}
				}
				fmt.Fprintf(w, `{"columns":[{"name":"count","type":"LONG"}],"dataset":[[%d]],"count":1}`, n)
			}
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		writes = append(writes, string(b))
		mu.Unlock()
		status, resp := http.StatusNoContent, ""
		if db.onWrite != nil {
			status, resp = db.onWrite(string(b))
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	snapshot := func(xs *[]string) func() []string {
		return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), *xs...)
		}
	}
	return srv, snapshot(&writes), snapshot(&execs)
}

// Rows already in the window would be duplicated at slightly different
// timestamps (the logger's receive time, not the collector's), so writing over
// them is refused by default, naming the tables and how many rows they hold.
func TestReplayLogs_RefusesToWriteOverAWindowThatAlreadyHasRows(t *testing.T) {
	srv, writes, _ := fakeQuestDB(t, fakeDB{existing: map[string]int{"panel_core": 3}})
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{coreVoltageLog(t)}, Write: true}

	_, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger())
	if err == nil || !strings.Contains(err.Error(), "panel_core (3 rows)") {
		t.Fatalf("err = %v, want a refusal naming panel_core (3 rows)", err)
	}
	if w := writes(); len(w) != 0 {
		t.Errorf("nothing should be written, got %d requests", len(w))
	}
}

// AllowOverlap is the explicit escape hatch: the replay writes even though the
// window already holds rows.
func TestReplayLogs_AllowOverlapWritesDespiteExistingRows(t *testing.T) {
	srv, writes, _ := fakeQuestDB(t, fakeDB{existing: map[string]int{"panel_core": 3}})
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{coreVoltageLog(t)}, Write: true, AllowOverlap: true}

	if _, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger()); err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if w := writes(); len(w) != 1 || !strings.HasPrefix(w[0], "panel_core,") {
		t.Errorf("want the panel_core row written, got %q", w)
	}
}

// With a staging suffix, rows go to the suffixed tables and the overlap guard
// checks those tables, so production data in the window doesn't block a
// replay into staging.
func TestReplayLogs_TableSuffixWritesToAndGuardsTheStagingTables(t *testing.T) {
	srv, writes, _ := fakeQuestDB(t, fakeDB{existing: map[string]int{"panel_core": 3}}) // production has rows
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{coreVoltageLog(t)}, Write: true, TableSuffix: "_replay"}

	if _, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger()); err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if w := writes(); len(w) != 1 || !strings.HasPrefix(w[0], "panel_core_replay,") {
		t.Errorf("want the row written to panel_core_replay, got %q", w)
	}
}

// Staging tables are clones of the production schema (column types,
// partitioning, DEDUP keys) so staged rows merge cleanly and re-running a
// replay into them stays idempotent. QuestDB omits WAL from SHOW CREATE TABLE
// output, so the clone states it explicitly (DEDUP requires it).
func TestReplayLogs_ClonesTheProductionSchemaForStagingTables(t *testing.T) {
	prod := "CREATE TABLE 'panel_core' ( \n\tdevice_id SYMBOL,\n\tts TIMESTAMP,\n\ttime_to_priority_shed LONG\n) timestamp(ts) PARTITION BY DAY\nDEDUP UPSERT KEYS(device_id,ts);"
	srv, _, execs := fakeQuestDB(t, fakeDB{ddl: map[string]string{"panel_core": prod}})
	opts := replayOptions{From: replayFrom, To: replayTo, Sources: []string{coreVoltageLog(t)}, Write: true, TableSuffix: "_replay"}

	if _, err := replayLogs(testReplayConfig(t, srv.URL), opts, nil, testLogger()); err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	var clone string
	for _, q := range execs() {
		if strings.HasPrefix(q, "CREATE TABLE IF NOT EXISTS 'panel_core_replay'") {
			clone = q
		}
	}
	if clone == "" {
		t.Fatalf("no staging clone created; /exec saw:\n%s", strings.Join(execs(), "\n"))
	}
	for _, want := range []string{"time_to_priority_shed LONG", "PARTITION BY DAY", "WAL", "DEDUP UPSERT KEYS(device_id,ts)"} {
		if !strings.Contains(clone, want) {
			t.Errorf("clone is missing %q:\n%s", want, clone)
		}
	}
	if strings.HasSuffix(clone, ";") {
		t.Errorf("clone should not carry a trailing semicolon:\n%s", clone)
	}
}

// A replay is only trustworthy if its coverage is visible: how much was read,
// what was skipped, the span actually replayed, and the largest silence inside
// it (a logger stall shows up here).
func TestReplayLogs_SummaryReportsCoverageOfTheWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path,
		logRecord{TS: at("12:59:00"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("1")},
		logRecord{TS: at("13:00:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("2")},
		logRecord{TS: at("13:00:31"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("3")},
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("torn line\n")
	f.Close()

	sum, err := replayLogs(testReplayConfig(t, "http://127.0.0.1:1"), replayOptions{From: replayFrom, To: replayTo, Sources: []string{path}}, nil, testLogger())
	if err != nil {
		t.Fatalf("replayLogs: %v", err)
	}
	if sum.Messages != 4 || sum.Malformed != 1 || sum.InWindow != 3 {
		t.Errorf("Messages/Malformed/InWindow = %d/%d/%d, want 4/1/3", sum.Messages, sum.Malformed, sum.InWindow)
	}
	if !sum.First.Equal(at("13:00:00")) || !sum.Last.Equal(at("13:00:31")) {
		t.Errorf("First/Last = %v/%v, want 13:00:00/13:00:31", sum.First, sum.Last)
	}
	if sum.LargestGap != 30*time.Second || !sum.LargestGapAt.Equal(at("13:00:01")) {
		t.Errorf("LargestGap = %v at %v, want 30s at 13:00:01", sum.LargestGap, sum.LargestGapAt)
	}
}
