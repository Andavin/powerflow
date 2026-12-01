package main

import (
	"bytes"
	"net"
	"net/url"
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

func hostPort(t *testing.T, baseURL string) (string, string) {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

// --write sends the replay to the QuestDB named on the command line (which
// overrides the config), into the staging tables given by --table-suffix.
func TestReplayCommand_WriteTargetsTheGivenQuestDBAndStagingSuffix(t *testing.T) {
	srv, writes, _ := fakeQuestDB(t, fakeDB{})
	host, port := hostPort(t, srv.URL)
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{
		"--config", replayConfigFile(t), "--questdb-host", host, "--questdb-port", port,
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z",
		"--write", "--table-suffix", "_replay", coreVoltageLog(t),
	}, nil, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("code = %d, stderr:\n%s", code, stderr.String())
	}
	if w := writes(); len(w) != 1 || !strings.HasPrefix(w[0], "panel_core_replay,") {
		t.Errorf("want the row written to panel_core_replay, got %q", w)
	}
	if !strings.Contains(stdout.String(), "written to QuestDB") {
		t.Errorf("output should say the rows were written:\n%s", stdout.String())
	}
}

// The suffix is spliced into SQL (count queries, CREATE TABLE), so anything
// but letters, digits and underscores is refused before any query runs.
func TestReplayCommand_RejectsATableSuffixThatIsNotAnIdentifier(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{"--config", replayConfigFile(t),
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z",
		"--write", "--table-suffix", "_x; DROP TABLE circuits", "/log"}, nil, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--table-suffix") {
		t.Errorf("code = %d, stderr = %q; want 2 and a message about --table-suffix", code, stderr.String())
	}
}

// --allow-overlap reaches the replay: with rows already in the window the
// command writes anyway instead of refusing.
func TestReplayCommand_AllowOverlapFlagWritesDespiteExistingRows(t *testing.T) {
	srv, writes, _ := fakeQuestDB(t, fakeDB{existing: map[string]int{"panel_core": 3}})
	host, port := hostPort(t, srv.URL)
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{
		"--config", replayConfigFile(t), "--questdb-host", host, "--questdb-port", port,
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z",
		"--write", "--allow-overlap", coreVoltageLog(t),
	}, nil, &stdout, &stderr)

	if code != 0 || len(writes()) != 1 {
		t.Errorf("code = %d, writes = %d; want 0 and the row written. stderr:\n%s", code, len(writes()), stderr.String())
	}
	// Without a suffix the rows go to the collector's own tables, which may be
	// a test database; "base" says which tables without implying production.
	if !strings.Contains(stdout.String(), "written to QuestDB, base tables") {
		t.Errorf("output should name the base tables:\n%s", stdout.String())
	}
}

// A write the overlap guard refuses sends nothing, and the output must say so
// rather than print the success headline over an empty summary.
func TestReplayCommand_RefusedWriteSaysNothingWasWritten(t *testing.T) {
	srv, writes, _ := fakeQuestDB(t, fakeDB{existing: map[string]int{"panel_core": 3}})
	host, port := hostPort(t, srv.URL)
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{
		"--config", replayConfigFile(t), "--questdb-host", host, "--questdb-port", port,
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z",
		"--write", coreVoltageLog(t),
	}, nil, &stdout, &stderr)

	out := stdout.String()
	if code != 1 || len(writes()) != 0 {
		t.Fatalf("code = %d, writes = %d; want 1 and nothing sent", code, len(writes()))
	}
	if !strings.Contains(out, "write FAILED: nothing was written") {
		t.Errorf("output should say the write failed and nothing was written:\n%s", out)
	}
	for _, wrong := range []string{"written to QuestDB,", "nothing in the logs falls inside the window"} {
		if strings.Contains(out, wrong) {
			t.Errorf("output wrongly says %q:\n%s", wrong, out)
		}
	}
}

// When a write fails after requests already reached QuestDB, some rows may
// have committed. The output must say so, and that re-running is safe but
// needs --allow-overlap (the committed rows now trip the overlap guard).
func TestReplayCommand_WriteThatFailsAfterSendingSaysRowsMayBeWritten(t *testing.T) {
	srv, writes := powerUsageRejecter(t)
	host, port := hostPort(t, srv.URL)
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{
		"--config", replayConfigFile(t), "--questdb-host", host, "--questdb-port", port,
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z",
		"--write", lugEnergyLog(t),
	}, nil, &stdout, &stderr)

	out := stdout.String()
	if code != 1 || len(writes()) == 0 {
		t.Fatalf("code = %d, writes = %d; want 1 after requests were sent", code, len(writes()))
	}
	for _, want := range []string{"write FAILED", "may have been written", "--allow-overlap"} {
		if !strings.Contains(out, want) {
			t.Errorf("output should contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "nothing was written") {
		t.Errorf("output wrongly says nothing was written:\n%s", out)
	}
}

// --allow-missing-schema writes even when devices have no $description, and
// without it the refusal says how to override.
func TestReplayCommand_AllowMissingSchemaFlagWritesAnyway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	// The panel is described but a circuit device is not: with the flag its
	// readings are written (to unknown_topics), without it nothing is.
	writeLog(t, path,
		logRecord{TS: at("12:59:00"), Topic: "ebus/5/dev-1/$description", Payload: coreDescription(t)},
		logRecord{TS: at("13:00:01"), Topic: "ebus/5/circuit-a/power/active-power", Payload: []byte("-40")},
		logRecord{TS: at("13:00:10"), Topic: "ebus/5/circuit-a/power/active-power", Payload: []byte("-41")},
	)
	srv, writes, _ := fakeQuestDB(t, fakeDB{})
	host, port := hostPort(t, srv.URL)
	args := []string{
		"--config", replayConfigFile(t), "--questdb-host", host, "--questdb-port", port,
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z", "--write",
	}

	var stdout, stderr bytes.Buffer
	if code := runReplayCommand(append(args, path), nil, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "--allow-missing-schema") {
		t.Fatalf("without the flag: code = %d, stderr = %q; want 1 and a hint naming --allow-missing-schema", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runReplayCommand(append(args, "--allow-missing-schema", path), nil, &stdout, &stderr); code != 0 || len(writes()) == 0 {
		t.Errorf("with the flag: code = %d, writes = %d; want 0 and rows written. stderr:\n%s", code, len(writes()), stderr.String())
	}
}

// A dry run is how a replay is checked before writing, so its summary warns
// about devices with no $description, names them, and says what that means.
func TestReplayCommand_DryRunWarnsAboutDevicesWithNoDescription(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeLog(t, path, logRecord{TS: at("13:00:01"), Topic: "ebus/5/dev-1/core/voltage", Payload: []byte("120.5")})
	var stdout, stderr bytes.Buffer
	code := runReplayCommand([]string{"--config", replayConfigFile(t),
		"--from", "2026-11-29T13:00:00Z", "--to", "2026-11-29T14:00:00Z", path}, nil, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("code = %d, stderr:\n%s", code, stderr.String())
	}
	for _, want := range []string{"no schema", "dev-1", "$description"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("summary should contain %q:\n%s", want, stdout.String())
		}
	}
}
