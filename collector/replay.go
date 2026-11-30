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
	from, to   time.Time
	flushEvery time.Duration
	logger     *slog.Logger

	state     *State
	collector *Collector
	energy    *EnergyTracker
	qdb       *QuestDBWriter

	clock   time.Time      // the logged time of the message being replayed
	pending []pendingWrite // node snapshots queued for the next flush cycle

	primed  map[string][]byte // latest pre-window $description per topic
	started bool              // first in-window message seen (primes applied)
}

func newReplayer(span SpanConfig, qdb *QuestDBWriter, from, to time.Time, flushEvery time.Duration, logger *slog.Logger) *replayer {
	r := &replayer{from: from, to: to, flushEvery: flushEvery, logger: logger, qdb: qdb}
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

// finish runs the last flush cycle for anything still queued.
func (r *replayer) finish() {
	if len(r.pending) == 0 {
		return
	}
	bufferBatch(r.pending, r.qdb, r.energy, r.state, false, allPinnedColumns(), r.logger)
	r.pending = nil
}
