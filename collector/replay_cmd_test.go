package main

import (
	"bytes"
	"path/filepath"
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

// replayConfigFile writes a minimal collector config naming the panel.
func replayConfigFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	writeTestFile(t, path, "span:\n  device_id: dev-1\n  topic_prefix: ebus/5\n")
	return path
}

// By default the command is a dry run: it prints the coverage and what it
// would write per table, and exits 0.
func TestReplayCommand_DryRunPrintsCoverageAndRows(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{
		"--config", replayConfigFile(t),
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z",
		filepath.Dir(coreVoltageLog(t)),
	}, nil, &stdout, &stderr)

	out := stdout.String()
	if code != 0 {
		t.Fatalf("code = %d, stderr:\n%s", code, stderr.String())
	}
	for _, want := range []string{"dry run", "replayed  2 messages", "panel_core", "1 rows"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// Without the panel's device id, panel topics don't match the topic base and
// fall through as unknown devices; the command refuses rather than misroute.
func TestReplayCommand_RequiresTheDeviceID(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yml")
	writeTestFile(t, cfg, "span:\n  topic_prefix: ebus/5\n")
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{"--config", cfg,
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z", "/log"}, nil, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "device_id") {
		t.Errorf("code = %d, stderr = %q; want 2 and a message about device_id", code, stderr.String())
	}
}
