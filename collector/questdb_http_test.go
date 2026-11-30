package main

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testWriter builds a QuestDBWriter pointed at the given base URL's host/port,
// using HTTP for ingestion.
func testWriter(t *testing.T, baseURL string, logger *slog.Logger) *QuestDBWriter {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	port, _ := strconv.Atoi(portStr)
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	w, err := NewQuestDBWriter(QuestDBConfig{Host: host, HTTPPort: port, ILPPort: port}, "dev-1", logger)
	if err != nil {
		t.Fatalf("NewQuestDBWriter: %v", err)
	}
	return w
}

// Flush must POST the buffered ILP to the /write endpoint and clear the buffer.
func TestQuestDBWriter_FlushPostsILPOverHTTP(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	var lastPath, lastMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, string(body))
		lastPath, lastMethod = r.URL.Path, r.Method
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	qw := testWriter(t, srv.URL, nil)
	props := map[string]interface{}{"hardware_version": float64(2), "l1_voltage": 123.4}
	qw.WriteNodeUpdate("core", props, time.Unix(0, 0), true, "")

	if err := qw.Flush(); err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("expected exactly 1 HTTP request, got %d", len(reqs))
	}
	if lastMethod != http.MethodPost {
		t.Errorf("expected POST, got %s", lastMethod)
	}
	if lastPath != "/write" {
		t.Errorf("expected path /write, got %s", lastPath)
	}
	if !bytes.Contains([]byte(reqs[0]), []byte(`hardware_version="2"`)) {
		t.Errorf("request body missing ILP payload: %q", reqs[0])
	}
}

// An empty buffer must not generate an HTTP request, and Flush must reset the
// buffer so the same rows are never sent twice.
func TestQuestDBWriter_FlushEmptyAndResets(t *testing.T) {
	var mu sync.Mutex
	count := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		count++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	qw := testWriter(t, srv.URL, nil)

	// Empty flush → no request.
	if err := qw.Flush(); err != nil {
		t.Fatalf("empty Flush error: %v", err)
	}
	// One write, two flushes → exactly one request (buffer reset after first).
	qw.WriteNodeUpdate("core", map[string]interface{}{"l1_voltage": 1.0}, time.Unix(0, 0), true, "")
	_ = qw.Flush()
	_ = qw.Flush()

	mu.Lock()
	defer mu.Unlock()
	if count != 1 {
		t.Fatalf("expected 1 request total, got %d", count)
	}
}

// A data error (HTTP 4xx) must be surfaced in the logs (per-line feedback) and
// must NOT be escalated as a transport failure — QuestDB isolates the bad table
// and commits the rest, so the writer keeps going.
func TestQuestDBWriter_DataErrorIsLoggedNotFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"cast error for column hardware_version","line":1}`)
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	qw := testWriter(t, srv.URL, logger)

	qw.WriteNodeUpdate("core", map[string]interface{}{"l1_voltage": 1.0}, time.Unix(0, 0), true, "")
	if err := qw.Flush(); err != nil {
		t.Fatalf("data error should not be returned as a fatal flush error, got: %v", err)
	}
	if !bytes.Contains(logBuf.Bytes(), []byte("hardware_version")) {
		t.Errorf("expected the QuestDB error body to be logged, got: %s", logBuf.String())
	}
}

// A transport failure (QuestDB unreachable) must retain the batch and replay it
// on the next successful flush, not drop it. Guards the spool peek/commit path:
// the payload survives the failed POST and is delivered once the server recovers.
func TestQuestDBWriter_RetainsAndReplaysOnTransportFailure(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			// Simulate a transport failure: drop the connection with no response
			// so the client's POST returns a non-nil error.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("test server does not support hijacking")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close()
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	host, portStr, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portStr)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	qw, err := NewQuestDBWriter(
		QuestDBConfig{Host: host, HTTPPort: port, ILPPort: port, SpoolDir: t.TempDir()},
		"dev-1", logger,
	)
	if err != nil {
		t.Fatalf("NewQuestDBWriter: %v", err)
	}

	// First flush hits the "down" server → transport failure → payload retained.
	qw.WriteNodeUpdate("core", map[string]interface{}{"l1_voltage": 1.0}, time.Unix(0, 0), true, "")
	if err := qw.Flush(); err == nil {
		t.Fatal("expected a transport-failure error on the first flush")
	}
	if !qw.spool.pending() {
		t.Fatal("payload must be retained after a transport failure, not dropped")
	}

	// Server recovers; the retry must replay the retained batch and clear the spool.
	down.Store(false)
	if err := qw.Flush(); err != nil {
		t.Fatalf("replay flush error: %v", err)
	}
	if qw.spool.pending() {
		t.Error("spool must be empty after a successful replay")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || !strings.Contains(got[0], "l1_voltage=1") {
		t.Errorf("server did not receive the replayed payload: %v", got)
	}
}

// Close must persist an unsent batch to the spool file when QuestDB is
// unreachable, so a graceful shutdown mid-outage replays it on restart instead
// of losing it.
func TestQuestDBWriter_ClosePersistsSpoolOnOutage(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Port 1 is not listening → the final flush is a transport failure.
	w, err := NewQuestDBWriter(
		QuestDBConfig{Host: "127.0.0.1", HTTPPort: 1, ILPPort: 1, SpoolDir: dir},
		"dev-1", logger,
	)
	if err != nil {
		t.Fatalf("NewQuestDBWriter: %v", err)
	}

	w.WriteNodeUpdate("core", map[string]interface{}{"l1_voltage": 1.0}, time.Unix(0, 0), true, "")
	_ = w.Close() // flush fails (unreachable); the batch must be persisted, not lost

	data, err := os.ReadFile(filepath.Join(dir, "retry.ilp"))
	if err != nil {
		t.Fatalf("Close must persist the unsent batch to disk: %v", err)
	}
	if !strings.Contains(string(data), "l1_voltage=1") {
		t.Errorf("persisted spool missing the batch: %q", data)
	}
}

// Close with no spool_dir and QuestDB unreachable must stay loud but safe: it
// can't persist the batch (memory-only), so it logs the unavoidable loss, does
// not panic, and leaves the batch pending in memory rather than dropping it.
func TestQuestDBWriter_CloseWithoutSpoolDirLogsLoss(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// Empty SpoolDir → memory-only; port 1 → the final flush is a transport failure.
	w, err := NewQuestDBWriter(
		QuestDBConfig{Host: "127.0.0.1", HTTPPort: 1, ILPPort: 1, SpoolDir: ""},
		"dev-1", logger,
	)
	if err != nil {
		t.Fatalf("NewQuestDBWriter: %v", err)
	}

	w.WriteNodeUpdate("core", map[string]interface{}{"l1_voltage": 1.0}, time.Unix(0, 0), true, "")
	_ = w.Close() // must not panic

	if !w.spool.pending() {
		t.Error("batch must remain pending in memory when it can't be persisted, not dropped")
	}
	if !bytes.Contains(logBuf.Bytes(), []byte("no questdb.spool_dir")) {
		t.Errorf("expected a loud data-loss log for the no-spool_dir path, got: %s", logBuf.String())
	}
}

// The constructor must not require a live server (HTTP client connects lazily),
// so a writer can be created even when QuestDB is briefly unreachable.
func TestNewQuestDBWriter_DoesNotDial(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Port 1 is not listening; the old TCP constructor would fail here.
	w, err := NewQuestDBWriter(QuestDBConfig{Host: "127.0.0.1", HTTPPort: 1, ILPPort: 1}, "dev-1", logger)
	if err != nil {
		t.Fatalf("constructor should not dial / fail: %v", err)
	}
	if w == nil {
		t.Fatal("expected a writer")
	}
}

// QuestDB names the suffixed table in a rejection. The writer must quarantine
// the column under the base name it builds rows with, or the self-heal never
// applies during a replay and that table's batches keep failing.
func TestQuestDBWriter_QuarantinesSuffixedTableRejectionsUnderBaseName(t *testing.T) {
	body := `{"code":"invalid","message":"failed to parse line protocol:\nerrors encountered on line(s):\nerror in line 1: table: circuits_replay, column: priority; cast error from protocol type: STRING to column type: LONG","line":1,"errorId":"x"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	qw := testWriter(t, srv.URL, nil)
	qw.SetTableSuffix("_replay")
	props := map[string]interface{}{"priority": "NEVER", "active-power": 5.0}

	qw.WriteNodeUpdate("c1", props, time.Unix(0, 0), true, "circuit")
	_ = qw.Flush()
	qw.WriteNodeUpdate("c1", props, time.Unix(5, 0), true, "circuit")

	if out := qw.buf.String(); strings.Contains(out, "priority") || !strings.Contains(out, "active_power=") {
		t.Errorf("after the rejection, priority should be dropped and the rest kept:\n%s", out)
	}
}
