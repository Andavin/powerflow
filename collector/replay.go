package main

import (
	"log/slog"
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
}

func newReplayer(span SpanConfig, qdb *QuestDBWriter, from, to time.Time, flushEvery time.Duration, logger *slog.Logger) *replayer {
	r := &replayer{from: from, to: to, flushEvery: flushEvery, logger: logger, qdb: qdb,
		strictSchema: span.StrictSchema, pins: allPinnedColumns(),
		nextFlush: from.Add(flushEvery)}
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
	if !r.started {
		r.started = true
		r.applyPrimed()
	}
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
