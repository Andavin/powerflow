package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"
)

// runSubcommand runs a named subcommand ("replay" or "ext"). ok is false when
// args don't start with one, leaving them to the collector's own flags.
func runSubcommand(args []string, stdin io.Reader, stdout, stderr io.Writer) (code int, ok bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "replay":
		return runReplayCommand(args[1:], stdin, stdout, stderr), true
	case "ext":
		return runExtCommand(args[1:], stdout, stderr), true
	}
	return 0, false
}

var tableSuffixPattern = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// runReplayCommand implements `span-collector replay`. Exit codes: 0 ok,
// 1 the replay failed, 2 bad usage.
func runReplayCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "/config/config.yml", "collector config: QuestDB address and span.device_id (a missing file means defaults plus SPAN_* env)")
	from := fs.String("from", "", "start of the window, inclusive (RFC 3339, e.g. 2026-11-29T13:24:46Z)")
	to := fs.String("to", "", "end of the window, exclusive (RFC 3339)")
	write := fs.Bool("write", false, "insert into QuestDB (without it, a dry run that writes nothing)")
	suffix := fs.String("table-suffix", "", "write to staging tables <table><suffix>, cloned from the base tables, instead of the base tables")
	allowOverlap := fs.Bool("allow-overlap", false, "write even if the target tables already hold rows in the window")
	allowMissingSchema := fs.Bool("allow-missing-schema", false, "write even if devices sent data before their $description was known (those readings are lost or misrouted)")
	qdbHost := fs.String("questdb-host", "", "QuestDB host (overrides the config)")
	qdbPort := fs.Int("questdb-port", 0, "QuestDB HTTP port (overrides the config)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	usage := func(format string, a ...interface{}) int {
		fmt.Fprintf(stderr, "replay: "+format+"\n", a...)
		return 2
	}
	if *from == "" || *to == "" {
		return usage("--from and --to are required; a replay never guesses its window")
	}
	fromT, err := time.Parse(time.RFC3339Nano, *from)
	if err != nil {
		return usage("--from: %v", err)
	}
	toT, err := time.Parse(time.RFC3339Nano, *to)
	if err != nil {
		return usage("--to: %v", err)
	}
	if !toT.After(fromT) {
		return usage("--to must be after --from")
	}
	if *suffix != "" && !tableSuffixPattern.MatchString(*suffix) {
		return usage("--table-suffix may only contain letters, digits and underscores (it becomes part of table names)")
	}
	if fs.NArg() == 0 {
		return usage("give at least one log directory, file, or - for stdin")
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		return usage("%v", err)
	}

	if *qdbHost != "" {
		cfg.QuestDB.Host = *qdbHost
	}
	if *qdbPort != 0 {
		cfg.QuestDB.HTTPPort = *qdbPort
	}

	opts := replayOptions{From: fromT.UTC(), To: toT.UTC(), Sources: fs.Args(),
		Write: *write, TableSuffix: *suffix, AllowOverlap: *allowOverlap,
		AllowMissingSchema: *allowMissingSchema}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	sum, err := replayLogs(cfg, opts, stdin, logger)
	printReplaySummary(stdout, opts, sum, err)
	if err != nil {
		fmt.Fprintf(stderr, "replay: %v\n", err)
		return 1
	}
	return 0
}

// printReplaySummary reports what the replay covered and wrote (or would). A
// failed replay gets a failure headline instead of the summary, which would
// describe a run that did not finish; the reason is printed to stderr.
func printReplaySummary(w io.Writer, opts replayOptions, sum replaySummary, err error) {
	window := fmt.Sprintf("window    %s to %s\n", opts.From.Format(time.RFC3339Nano), opts.To.Format(time.RFC3339Nano))
	target := "base tables"
	if opts.TableSuffix != "" {
		target = "staging tables (suffix " + opts.TableSuffix + ")"
	}
	if err != nil {
		switch {
		case opts.Write && sum.Sent > 0:
			fmt.Fprintf(w, "write FAILED partway: rows already sent to QuestDB (%s) may have been written\n", target)
			fmt.Fprintln(w, "re-run    once the cause is fixed, with --allow-overlap: DEDUP drops rows already")
			fmt.Fprintln(w, "          written, and without it the overlap guard refuses the window they are in")
		case opts.Write:
			fmt.Fprintln(w, "write FAILED: nothing was written to QuestDB")
		default:
			fmt.Fprintln(w, "dry run FAILED: nothing was written")
		}
		fmt.Fprint(w, window)
		return
	}
	if opts.Write {
		fmt.Fprintf(w, "written to QuestDB, %s\n", target)
	} else {
		fmt.Fprintln(w, "dry run: nothing was written (add --write to insert)")
	}
	fmt.Fprint(w, window)
	fmt.Fprintf(w, "read      %d messages (%d malformed lines skipped)\n", sum.Messages, sum.Malformed)
	if sum.InWindow == 0 {
		fmt.Fprintln(w, "replayed  0 messages: nothing in the logs falls inside the window")
	} else {
		fmt.Fprintf(w, "replayed  %d messages, %s to %s (largest gap %s at %s)\n", sum.InWindow,
			sum.First.Format(time.RFC3339Nano), sum.Last.Format(time.RFC3339Nano),
			sum.LargestGap, sum.LargestGapAt.Format(time.RFC3339Nano))
	}
	tables := make([]string, 0, len(sum.Rows))
	for t := range sum.Rows {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	for _, t := range tables {
		fmt.Fprintf(w, "rows      %-28s %d rows\n", t, sum.Rows[t])
	}
	if len(sum.Undescribed) > 0 {
		fmt.Fprintf(w, "no schema %d device(s) sent data before their $description was known: %s\n",
			len(sum.Undescribed), strings.Join(sum.Undescribed, ", "))
		fmt.Fprintln(w, "          without the panel's, readings are held back and lost; with it, a device lacking")
		fmt.Fprintln(w, "          its own lands in unknown_topics. Add an earlier hour file holding them, first")
	}
	if sum.Passes > 1 {
		fmt.Fprintf(w, "passes    %d (QuestDB rejected columns; the window was re-sent without them)\n", sum.Passes)
	}
}
