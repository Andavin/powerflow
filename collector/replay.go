package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// replayer feeds logged MQTT messages through the live collector's own
// pipeline (Collector → State → bufferBatch) with the clock set to each
// message's logged time, so the rows it produces are the rows a running
// collector would have written at that moment. It never touches MQTT.
type replayer struct {
	from, to     time.Time
	flushEvery   time.Duration
	strictSchema bool            // span.strict_schema, as the live collector applies it
	pins         map[string]bool // pinned columns strict schema always keeps
	logger       *slog.Logger

	state     *State
	collector *Collector
	energy    *EnergyTracker
	qdb       *QuestDBWriter

	clock   time.Time      // the logged time of the message being replayed
	pending []pendingWrite // node snapshots queued for the next flush cycle

	nextFlush time.Time // next flush-cycle boundary, on a grid from --from

	primed  map[string][]byte // latest pre-window $description per topic
	started bool              // first in-window message seen (primes applied)
	schema  *schemaCoverage   // devices with window data but no $description

	cov coverage // what of the window was actually replayed
}

func newReplayer(span SpanConfig, qdb *QuestDBWriter, from, to time.Time, flushEvery time.Duration, logger *slog.Logger) *replayer {
	r := &replayer{from: from, to: to, flushEvery: flushEvery, logger: logger, qdb: qdb,
		strictSchema: span.StrictSchema, pins: allPinnedColumns(),
		nextFlush: from.Add(flushEvery), schema: newSchemaCoverage(span.TopicPrefix)}
	r.state = NewState(span.DeviceID, logger, span.parsedReadinessGrace)
	r.state.SetClock(r.now)
	r.energy = NewEnergyTracker(logger)
	r.collector = NewCollector(r.state, span, logger, r.onUpdate)
	r.collector.SetClock(r.now)
	return r
}

func (r *replayer) now() time.Time { return r.clock }

// onUpdate mirrors the live collector's: queue the node's current snapshot,
// stamped with the update's (logged) time.
func (r *replayer) onUpdate(u UpdateResult) {
	r.pending = append(r.pending, pendingWrite{
		nodeID: u.NodeID,
		props:  r.state.NodeValues(u.NodeID),
		ts:     u.Timestamp,
	})
}

// handle replays one logged message. Only the window [from, to) is replayed;
// before it, the latest $description per device is kept for priming.
func (r *replayer) handle(rec logRecord) error {
	if rec.TS.Before(r.from) {
		r.schema.observe(rec.Topic, rec.TS, false)
		if strings.HasSuffix(rec.Topic, "/$description") {
			if r.primed == nil {
				r.primed = make(map[string][]byte)
			}
			r.primed[rec.Topic] = rec.Payload
		}
		return nil
	}
	if !rec.TS.Before(r.to) {
		return nil
	}
	r.schema.observe(rec.Topic, rec.TS, true)
	if !r.started {
		r.started = true
		r.cov.First = rec.TS
		r.applyPrimed()
	} else if gap := rec.TS.Sub(r.cov.Last); gap > r.cov.LargestGap {
		r.cov.LargestGap, r.cov.LargestGapAt = gap, r.cov.Last
	}
	r.cov.InWindow++
	r.cov.Last = rec.TS
	// Run the flush cycle the live collector's ticker would have run before this
	// message arrived. Boundaries with nothing queued were no-ops live, so one
	// cycle covers any number of empty boundaries.
	if !rec.TS.Before(r.nextFlush) {
		r.cycle()
		skipped := rec.TS.Sub(r.nextFlush)/r.flushEvery + 1
		r.nextFlush = r.nextFlush.Add(skipped * r.flushEvery)
	}
	r.clock = rec.TS
	r.collector.Handle(rec.Topic, rec.Payload)
	return nil
}

// applyPrimed loads the descriptions seen before the window, as if they had
// arrived at its start. Without them a mid-stream window has no schema and
// every update would wait in the pre-description buffer.
func (r *replayer) applyPrimed() {
	topics := make([]string, 0, len(r.primed))
	for t := range r.primed {
		topics = append(topics, t)
	}
	sort.Strings(topics)
	r.clock = r.from
	for _, t := range topics {
		r.collector.Handle(t, r.primed[t])
	}
}

// cycle does one flush cycle's work, as the live collector's ticker does:
// queued node snapshots, then energy deltas from current state.
func (r *replayer) cycle() {
	if len(r.pending) == 0 {
		return
	}
	bufferBatch(r.pending, r.qdb, r.energy, r.state, r.strictSchema, r.pins, r.logger)
	r.pending = r.pending[:0]
}

// finish runs the last flush cycle for anything still queued.
func (r *replayer) finish() {
	r.cycle()
}

// replayOptions selects what to replay and where to.
type replayOptions struct {
	From, To time.Time // window [From, To)
	Sources  []string  // log directories, files, or "-" for stdin
	Write    bool      // send to QuestDB; false is a dry run

	// TableSuffix sends every row to "<table><suffix>" (staging tables) so the
	// result can be validated before it is merged into production.
	TableSuffix string

	// AllowOverlap writes even if the target tables already hold rows in the
	// window. Off by default: those rows would be duplicated at slightly
	// different timestamps.
	AllowOverlap bool

	// AllowMissingSchema writes even if devices sent data in the window
	// before their $description was known. Off by default: those readings are
	// lost or misrouted (see checkSchema).
	AllowMissingSchema bool
}

// coverage describes what of the window was actually replayed.
type coverage struct {
	InWindow     int           // records inside [From, To), i.e. replayed
	First, Last  time.Time     // first and last replayed record
	LargestGap   time.Duration // longest silence between consecutive replayed records
	LargestGapAt time.Time     // when that silence began
}

// replaySummary reports what a replay did (or, in a dry run, would do).
type replaySummary struct {
	Messages  int // valid records read from the sources (all, not just the window)
	Malformed int // lines skipped because they were not valid records
	coverage

	Rows   map[string]int // rows per table, from the final pass
	Passes int            // >1 when QuestDB rejected columns and the window was re-sent
	Sent   int            // write requests that reached QuestDB, across passes

	// Undescribed lists devices that sent data in the window before their
	// $description was known (see checkSchema for what that costs).
	Undescribed []string
}

// sendBytes is how much buffered line protocol triggers a send (or, in a dry
// run, a count-and-discard), keeping memory flat over long windows.
const sendBytes = 1 << 20

// replayLogs replays the window from the given sources through the collector
// pipeline. It is a separate process from any running collector and shares
// nothing with it: no MQTT connection, no health server, no watchdog, and no
// retry spool.
//
// A column QuestDB rejects is quarantined (as in the live writer), but the
// request's rows for that table are lost; so after a pass that quarantined
// anything, the whole window is replayed again without those columns. DEDUP
// makes re-sending rows that already committed harmless. A rejection that
// teaches the quarantine nothing new would recur, so it fails the replay.
func replayLogs(cfg *Config, opts replayOptions, stdin io.Reader, logger *slog.Logger) (replaySummary, error) {
	qcfg := cfg.QuestDB
	qcfg.SpoolDir = "" // never touch a live collector's retry spool
	qw, err := NewQuestDBWriter(qcfg, cfg.Span.DeviceID, logger)
	if err != nil {
		return replaySummary{}, err
	}
	qw.SetTableSuffix(opts.TableSuffix)

	// stdin can only be read once, but the schema check and a re-pass read
	// the sources again.
	if opts.Write {
		sources, cleanup, err := copyStdinSource(opts.Sources, stdin)
		if err != nil {
			return replaySummary{}, err
		}
		defer cleanup()
		opts.Sources = sources
	}

	if opts.Write && !opts.AllowMissingSchema {
		if err := checkSchema(cfg.Span, opts); err != nil {
			return replaySummary{}, err
		}
	}
	if opts.Write && opts.TableSuffix != "" {
		if err := cloneStagingTables(qw, opts.TableSuffix); err != nil {
			return replaySummary{}, err
		}
	}
	if opts.Write && !opts.AllowOverlap {
		if err := checkWindowEmpty(qw, cfg.Span.DeviceID, opts); err != nil {
			return replaySummary{}, err
		}
	}

	var sum replaySummary
	for {
		sum.Passes++
		sum.Rows = map[string]int{}
		before := qw.quarantineSize()
		if err := replayPass(cfg, opts, stdin, qw, &sum, logger); err != nil {
			return sum, err
		}
		if !opts.Write || qw.quarantineSize() == before {
			return sum, nil
		}
		logger.Warn("QuestDB rejected columns; replaying the window again without them", "pass", sum.Passes)
	}
}

// errPastWindow stops checkSchema's read at the first record past --to.
var errPastWindow = errors.New("past the replay window")

// checkSchema reads the sources once before anything is written and refuses
// the write when a device sent data in the window before its $description was
// known. Until the panel's own description arrives, every reading (any
// device's) waits in the pre-description buffer and collapses into one row per
// node when it lands, or is never written if it doesn't; with the panel
// described, a child device without one has its rows land in unknown_topics.
// QuestDB has no row-level delete.
func checkSchema(span SpanConfig, opts replayOptions) error {
	cov := newSchemaCoverage(span.TopicPrefix)
	reader := logReader{}
	err := reader.each(opts.Sources, func(rec logRecord) error {
		if !rec.TS.Before(opts.To) {
			return errPastWindow // records are in time order: nothing later matters
		}
		cov.observe(rec.Topic, rec.TS, !rec.TS.Before(opts.From))
		return nil
	})
	if err != nil && !errors.Is(err, errPastWindow) {
		return err
	}
	if missing := cov.missing(); len(missing) > 0 {
		return fmt.Errorf("%d device(s) sent data in the window before their $description was known "+
			"(%s): without the panel's description readings are held back and lost, and with it a "+
			"device lacking its own lands in unknown_topics. Add an earlier hour file holding their "+
			"$description as the first source: logger 0.2.0+ copies it to the top of every file, older "+
			"logs have it only after a logger reconnect. To write them anyway, pass --allow-missing-schema", len(missing), strings.Join(missing, ", "))
	}
	return nil
}

// checkWindowEmpty refuses a write into a window where any collector table
// already holds rows for this device. Replayed rows carry the logger's receive
// time, not the collector's, so they would duplicate rather than replace them.
func checkWindowEmpty(qw *QuestDBWriter, deviceID string, opts replayOptions) error {
	var busy []string
	for _, base := range collectorTables() {
		table := base + opts.TableSuffix
		n, err := qw.queryCount(fmt.Sprintf(
			"SELECT count() FROM %s WHERE device_id = '%s' AND ts >= '%s' AND ts < '%s'",
			table, strings.ReplaceAll(deviceID, "'", "''"), questTime(opts.From), questTime(opts.To)))
		if err != nil {
			return fmt.Errorf("checking %s for rows already in the window: %w", table, err)
		}
		if n > 0 {
			busy = append(busy, fmt.Sprintf("%s (%d rows)", table, n))
		}
	}
	if len(busy) > 0 {
		return fmt.Errorf("the window already holds data in %s; replaying over it would duplicate "+
			"readings at slightly different timestamps. Choose a window with no data, write to "+
			"staging tables, or allow the overlap explicitly", strings.Join(busy, ", "))
	}
	return nil
}

// cloneStagingTables creates each collector table's staging copy
// ("<table><suffix>") with the production table's exact schema — column types,
// partitioning and DEDUP keys — so staged rows merge cleanly and re-running a
// replay into staging stays idempotent. Existing staging tables are kept.
func cloneStagingTables(qw *QuestDBWriter, suffix string) error {
	for _, base := range collectorTables() {
		ddl, exists, err := qw.showCreateTable(base)
		if err != nil {
			return fmt.Errorf("reading the schema of %s: %w", base, err)
		}
		if !exists {
			continue
		}
		clone, err := stagingDDL(ddl, base, base+suffix)
		if err != nil {
			return err
		}
		if err := qw.execHTTP(clone); err != nil {
			return fmt.Errorf("creating staging table %s: %w", base+suffix, err)
		}
	}
	return nil
}

var (
	createTableHead = regexp.MustCompile(`^\s*CREATE TABLE\s+'?([A-Za-z0-9_]+)'?`)
	walKeyword      = regexp.MustCompile(`\bWAL\b`)
)

// stagingDDL rewrites SHOW CREATE TABLE output for base into an idempotent
// CREATE for the staging table. QuestDB leaves WAL out of that output even for
// WAL tables, and DEDUP requires WAL, so it is stated explicitly.
func stagingDDL(ddl, base, staging string) (string, error) {
	m := createTableHead.FindStringSubmatchIndex(ddl)
	if m == nil || ddl[m[2]:m[3]] != base {
		return "", fmt.Errorf("unexpected schema for %s: %.80q", base, ddl)
	}
	out := "CREATE TABLE IF NOT EXISTS '" + staging + "'" + ddl[m[1]:]
	out = strings.TrimSuffix(strings.TrimSpace(out), ";")
	if strings.Contains(out, "DEDUP") && !walKeyword.MatchString(out) {
		out = strings.Replace(out, "DEDUP", "WAL\nDEDUP", 1)
	}
	return out, nil
}

// questTime formats a time as a QuestDB timestamp literal.
func questTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000Z")
}

var ddlTableName = regexp.MustCompile(`CREATE TABLE IF NOT EXISTS (\w+)`)

// collectorTables lists every table the collector writes, from its DDL.
func collectorTables() []string {
	var tables []string
	for _, ddl := range tableDDL {
		if m := ddlTableName.FindStringSubmatch(ddl); m != nil {
			tables = append(tables, m[1])
		}
	}
	return tables
}

// copyStdinSource copies stdin to a temporary file (in $TMPDIR) when "-" is
// among the sources, and returns the sources with "-" pointing at the copy.
func copyStdinSource(sources []string, stdin io.Reader) ([]string, func(), error) {
	out := append([]string(nil), sources...)
	cleanup := func() {}
	for i, src := range out {
		if src != "-" {
			continue
		}
		if stdin == nil {
			return nil, cleanup, fmt.Errorf("source \"-\" given but no stdin available")
		}
		f, err := os.CreateTemp("", "span-replay-stdin-*.ndjson")
		if err != nil {
			return nil, cleanup, err
		}
		cleanup = func() { os.Remove(f.Name()) }
		_, err = io.Copy(f, stdin)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			cleanup()
			return nil, func() {}, fmt.Errorf("copy stdin: %w", err)
		}
		out[i] = f.Name()
		break // stdin can be named once; a second "-" would read nothing
	}
	return out, cleanup, nil
}

// replayPass reads the sources once, replaying the window with a fresh
// collector state, and sends (or in a dry run, counts) what it produces.
func replayPass(cfg *Config, opts replayOptions, stdin io.Reader, qw *QuestDBWriter, sum *replaySummary, logger *slog.Logger) error {
	drain := func() error {
		countRows(qw.buf.Bytes(), sum.Rows)
		if !opts.Write {
			qw.discardBuffer()
			return nil
		}
		// Nothing buffered means nothing to send, and nothing to judge:
		// qw.rejection still describes the previous send, which was handled.
		if qw.buf.Len() == 0 {
			return nil
		}
		before := qw.quarantineSize()
		if err := qw.Flush(); err != nil {
			return err
		}
		sum.Sent++
		// A rejection that taught the quarantine a new column is healed by the
		// re-pass. One that didn't (no column named, or a column of a table
		// whose rows are always sent in full) would recur, so those rows can't
		// be written by re-sending.
		if qw.rejection != "" && qw.quarantineSize() == before {
			return fmt.Errorf("QuestDB rejected rows that re-sending cannot recover, so they were not written: %s", qw.rejection)
		}
		return nil
	}

	r := newReplayer(cfg.Span, qw, opts.From, opts.To, cfg.QuestDB.parsed, logger)
	reader := logReader{Stdin: stdin}
	err := reader.each(opts.Sources, func(rec logRecord) error {
		if err := r.handle(rec); err != nil {
			return err
		}
		if qw.buf.Len() >= sendBytes {
			return drain()
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.finish()
	sum.Messages, sum.Malformed = reader.Lines-reader.Malformed, reader.Malformed
	sum.coverage = r.cov
	sum.Undescribed = r.schema.missing()
	return drain()
}

// countRows tallies line-protocol rows per table (the name before the first
// ',' or ' '; table names are plain identifiers).
func countRows(buf []byte, into map[string]int) {
	for _, line := range bytes.Split(buf, []byte{'\n'}) {
		if i := bytes.IndexAny(line, ", "); i > 0 {
			into[string(line[:i])]++
		}
	}
}
