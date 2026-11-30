package main

import (
	"bytes"
	"strings"
	"testing"
)

// A replay without an explicit window is refused as a usage error (exit 2)
// rather than replaying everything in the logs.
func TestReplayCommand_RequiresAWindow(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{"--from", "2026-11-29T13:00:00Z", "/log"}, nil, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--to") {
		t.Errorf("code = %d, stderr = %q; want 2 and a message naming --to", code, stderr.String())
	}
}
