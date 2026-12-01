package main

import (
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A raw-log line carries the logger's receive time, the MQTT topic and the
// payload; all three must survive parsing, the timestamp to the microsecond.
func TestParseLogLine_ReadsTimestampTopicAndPayload(t *testing.T) {
	rec, err := parseLogLine([]byte(`{"ts":"2026-11-29T13:24:47.123456Z","topic":"ebus/5/dev-1/core/voltage","payload":"120.5"}`))
	if err != nil {
		t.Fatalf("parseLogLine: %v", err)
	}
	if want := time.Date(2026, 11, 29, 13, 24, 47, 123456000, time.UTC); !rec.TS.Equal(want) {
		t.Errorf("TS = %v, want %v", rec.TS, want)
	}
	if rec.Topic != "ebus/5/dev-1/core/voltage" {
		t.Errorf("Topic = %q", rec.Topic)
	}
	if string(rec.Payload) != "120.5" {
		t.Errorf("Payload = %q, want 120.5", rec.Payload)
	}
}

// mqttlog stores payloads that are not valid UTF-8 as base64 with
// "enc":"base64"; the replay must hand the collector the original bytes.
func TestParseLogLine_DecodesBase64Payload(t *testing.T) {
	rec, err := parseLogLine([]byte(`{"ts":"2026-11-29T13:24:47Z","topic":"t","payload":"AP8=","enc":"base64"}`))
	if err != nil {
		t.Fatalf("parseLogLine: %v", err)
	}
	if string(rec.Payload) != "\x00\xff" {
		t.Errorf("Payload = %q, want the decoded bytes 00 ff", rec.Payload)
	}
}

// A record with no topic cannot be routed anywhere; it must be rejected as
// malformed rather than handed to the collector.
func TestParseLogLine_RejectsRecordWithoutTopic(t *testing.T) {
	if _, err := parseLogLine([]byte(`{"ts":"2026-11-29T13:24:47Z","payload":"x"}`)); err == nil {
		t.Fatal("expected an error for a record with no topic")
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readTopics(t *testing.T, r *logReader, sources ...string) []string {
	t.Helper()
	var topics []string
	if err := r.each(sources, func(rec logRecord) error {
		topics = append(topics, rec.Topic)
		return nil
	}); err != nil {
		t.Fatalf("each: %v", err)
	}
	return topics
}

// A log file is read in order; a malformed line (e.g. one torn by a crash) is
// counted and skipped rather than aborting the replay.
func TestLogReader_ReadsFileInOrderSkippingMalformedLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-11-29T13.ndjson")
	writeTestFile(t, path, `{"ts":"2026-11-29T13:00:00Z","topic":"a","payload":"1"}
not json
{"ts":"2026-11-29T13:00:01Z","topic":"b","payload":"2"}
`)
	var r logReader
	got := readTopics(t, &r, path)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("topics = %v, want [a b]", got)
	}
	if r.Malformed != 1 {
		t.Errorf("Malformed = %d, want 1", r.Malformed)
	}
}

// A log directory is read as its hourly files in name (= chronological) order,
// whatever order they were created in; non-log files such as mqttlog's
// .status.json are ignored.
func TestLogReader_ReadsDirectoryHourFilesInNameOrder(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "2026-11-29T14.ndjson"), `{"ts":"2026-11-29T14:00:00Z","topic":"later","payload":"1"}`+"\n")
	writeTestFile(t, filepath.Join(dir, "2026-11-29T13.ndjson"), `{"ts":"2026-11-29T13:00:00Z","topic":"earlier","payload":"1"}`+"\n")
	writeTestFile(t, filepath.Join(dir, ".status.json"), `{"ok":true}`)
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "not a log\n")

	var r logReader
	got := readTopics(t, &r, dir)
	if len(got) != 2 || got[0] != "earlier" || got[1] != "later" {
		t.Errorf("topics = %v, want [earlier later]", got)
	}
}

// Archived hour files are often gzipped (e.g. kept on a Pi); they are read
// transparently and still sort into time order with uncompressed ones.
func TestLogReader_ReadsGzippedHourFiles(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "2026-11-29T13.ndjson.gz"))
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	if _, err := zw.Write([]byte(`{"ts":"2026-11-29T13:00:00Z","topic":"compressed","payload":"1"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	writeTestFile(t, filepath.Join(dir, "2026-11-29T14.ndjson"), `{"ts":"2026-11-29T14:00:00Z","topic":"plain","payload":"1"}`+"\n")

	var r logReader
	got := readTopics(t, &r, dir)
	if len(got) != 2 || got[0] != "compressed" || got[1] != "plain" {
		t.Errorf("topics = %v, want [compressed plain]", got)
	}
}

// "-" reads from stdin, so logs on another machine can be streamed in without
// any network code in the tool: ssh pi 'cat /log/*.ndjson' | ... replay ... -
func TestLogReader_ReadsStdinForDash(t *testing.T) {
	r := logReader{Stdin: strings.NewReader(`{"ts":"2026-11-29T13:00:00Z","topic":"piped","payload":"1"}` + "\n")}
	got := readTopics(t, &r, "-")
	if len(got) != 1 || got[0] != "piped" {
		t.Errorf("topics = %v, want [piped]", got)
	}
}

// mqttlog writes records in arrival order (2M records from both loggers on
// 2026-11-29 never step backwards). A record that jumps back means mixed
// sources (e.g. both loggers' files in one run); replaying that would feed the
// collector a scrambled timeline, so the reader must fail loudly instead.
func TestLogReader_RejectsRecordsThatGoBackInTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed.ndjson")
	writeTestFile(t, path, `{"ts":"2026-11-29T13:00:10Z","topic":"a","payload":"1"}
{"ts":"2026-11-29T13:00:00Z","topic":"b","payload":"2"}
`)
	var r logReader
	err := r.each([]string{path}, func(logRecord) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "out of order") {
		t.Fatalf("err = %v, want an out-of-order error", err)
	}
}
