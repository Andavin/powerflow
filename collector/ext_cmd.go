package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

// extSource is one configured device. poll reads it once and returns the rows
// to write; on error nothing from that poll is written.
type extSource interface {
	poll(ctx context.Context, now time.Time) ([]extLine, error)
	describe() string
}

// errSourceHalted marks a source that stopped itself (its address now reaches
// another device, or its circuit id belongs to another source). It never
// recovers without a config fix and restart, so it is not polled again.
var errSourceHalted = errors.New("source stopped")

// extIDClaims records which source owns each circuit id, so two sources can
// never write the same circuit (and double its energy).
type extIDClaims struct {
	mu     sync.Mutex
	owners map[string]string
}

func newExtIDClaims() *extIDClaims { return &extIDClaims{owners: map[string]string{}} }

// claim registers id for owner, or reports the source that already owns it.
func (c *extIDClaims) claim(id, owner string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if other, taken := c.owners[id]; taken && other != owner {
		return fmt.Errorf("%w: circuit id %s is already written by %s; give one of them a different id: and restart",
			errSourceHalted, id, other)
	}
	c.owners[id] = owner
	return nil
}

// extFailureLogEvery is how often a source that keeps failing is logged again,
// so a charger that is switched off does not log every poll.
const extFailureLogEvery = 5 * time.Minute

// runExtCommand implements `span-collector ext`: read the loads SPAN cannot see
// and write them to the ext_* tables. It never touches MQTT or SPAN tables.
// Exit codes: 0 ok, 1 failed, 2 bad usage.
func runExtCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ext", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "/config/ext-circuits.yml", "ext collector config: QuestDB address and the sources to read")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := LoadExtConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}
	logger := SetupLogger(cfg.Logging)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := runExt(ctx, cfg, logger); err != nil {
		logger.Error("ext collector failed", "error", err)
		return 1
	}
	return 0
}

// runExt creates the ext tables, polls every source on its own interval and
// flushes rows to QuestDB until ctx is done, then flushes what is left.
func runExt(ctx context.Context, cfg *ExtConfig, logger *slog.Logger) error {
	logger.Info("starting span-collector ext", "version", version, "sources", len(cfg.Sources),
		"questdb", fmt.Sprintf("http://%s:%d", cfg.QuestDB.Host, cfg.QuestDB.HTTPPort))

	qw, err := NewQuestDBWriter(cfg.QuestDB, "", logger)
	if err != nil {
		return err
	}
	if cfg.QuestDB.CreateTables {
		for _, ddl := range extTableDDL() {
			if err := qw.execHTTP(ddl); err != nil {
				return fmt.Errorf("ext table DDL failed: %w\n  statement: %s", err, ddl)
			}
		}
	}
	if err := verifyExtColumns(qw); err != nil {
		return err
	}

	rows := make(chan []extLine, 64)
	claims := newExtIDClaims()
	var pollers sync.WaitGroup
	for _, sc := range cfg.Sources {
		src := extModules[sc.Type].newSource(sc, logger, claims)
		pollers.Add(1)
		go func() {
			defer pollers.Done()
			pollSource(ctx, src, sc.pollInterval, rows, logger.With("source", src.describe()))
		}()
	}
	go func() {
		pollers.Wait()
		close(rows)
	}()

	ticker := time.NewTicker(cfg.QuestDB.parsed)
	defer ticker.Stop()
	for {
		select {
		case batch, ok := <-rows:
			if !ok {
				// Every poller has stopped (ctx done): write what is left.
				return qw.Close()
			}
			for _, l := range batch {
				qw.emit(l.table, l.line)
			}
		case <-ticker.C:
			if err := qw.Flush(); err != nil {
				logger.Warn("QuestDB flush failed; rows kept for retry", "error", err)
			}
		}
	}
}

// pollSource polls one device every interval until ctx is done. Failures are
// logged when they start, every extFailureLogEvery while they last, and when
// the device recovers.
func pollSource(ctx context.Context, src extSource, interval time.Duration, rows chan<- []extLine, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var failingSince, lastLogged time.Time
	failures := 0
	for {
		now := time.Now()
		pctx, cancel := context.WithTimeout(ctx, interval)
		lines, err := src.poll(pctx, now)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, errSourceHalted):
			logger.Error("source stopped; fix the config and restart to resume it", "error", err)
			return
		case err != nil:
			failures++
			if failingSince.IsZero() {
				failingSince = now
			}
			if lastLogged.IsZero() || now.Sub(lastLogged) >= extFailureLogEvery {
				logger.Warn("source poll failed; retrying", "error", err, "failures", failures,
					"failing_for", now.Sub(failingSince).Round(time.Second))
				lastLogged = now
			}
		default:
			if failures > 0 {
				logger.Info("source recovered", "failed_polls", failures,
					"outage", now.Sub(failingSince).Round(time.Second))
				failures, failingSince, lastLogged = 0, time.Time{}, time.Time{}
			}
			if len(lines) > 0 {
				select {
				case rows <- lines:
				case <-ctx.Done():
					return
				}
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// verifyExtColumns refuses to start when an ext table's live column type
// differs from its definition. ADD COLUMN IF NOT EXISTS never changes an
// existing column, and QuestDB would reject that table's rows on every flush;
// the quarantine can't help because ext rows are built whole.
func verifyExtColumns(qw *QuestDBWriter) error {
	live := map[string]map[string]string{}
	for _, t := range extTables {
		cols, err := qw.fetchColumnTypes(t.name)
		if err != nil {
			return fmt.Errorf("checking %s column types: %w", t.name, err)
		}
		live[t.name] = cols
	}
	mismatches := extColumnMismatches(live)
	if len(mismatches) == 0 {
		return nil
	}
	msgs := make([]string, len(mismatches))
	for i, m := range mismatches {
		msgs[i] = m.String()
	}
	return fmt.Errorf("ext table column types differ from what the collector writes, so QuestDB would reject those rows: %s "+
		"(drop the column, or the table if its data is disposable, and restart: it is recreated with the right type)",
		strings.Join(msgs, "; "))
}
