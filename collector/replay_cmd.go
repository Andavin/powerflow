package main

import (
	"flag"
	"fmt"
	"io"
)

// runReplayCommand implements `span-collector replay`. Exit codes: 0 ok,
// 1 the replay failed, 2 bad usage.
func runReplayCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	from := fs.String("from", "", "start of the window, inclusive (RFC 3339, e.g. 2026-11-29T13:24:46Z)")
	to := fs.String("to", "", "end of the window, exclusive (RFC 3339)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *from == "" || *to == "" {
		fmt.Fprintln(stderr, "replay: --from and --to are required; a replay never guesses its window")
		return 2
	}
	return 0
}
