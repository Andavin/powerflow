package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// logRecord is one MQTT message as captured by the raw logger (mqttlog): the
// logger's own receive time, the topic, and the payload bytes.
type logRecord struct {
	TS      time.Time
	Topic   string
	Payload []byte
}

// rawLogRecord is the NDJSON shape mqttlog writes, one object per line:
//
//	{"ts":"2026-11-29T13:24:47.123456Z","topic":"ebus/5/...","payload":"..."}
type rawLogRecord struct {
	TS      string `json:"ts"`
	Topic   string `json:"topic"`
	Payload string `json:"payload"`
	// Enc is "base64" when the payload was not valid UTF-8.
	Enc string `json:"enc"`
}

// parseLogLine decodes one raw-log line into a logRecord.
func parseLogLine(line []byte) (logRecord, error) {
	var raw rawLogRecord
	if err := json.Unmarshal(line, &raw); err != nil {
		return logRecord{}, fmt.Errorf("not a log record: %w", err)
	}
	if raw.Topic == "" {
		return logRecord{}, fmt.Errorf("record has no topic")
	}
	ts, err := time.Parse(time.RFC3339Nano, raw.TS)
	if err != nil {
		return logRecord{}, fmt.Errorf("bad ts %q: %w", raw.TS, err)
	}
	payload := []byte(raw.Payload)
	if raw.Enc == "base64" {
		if payload, err = base64.StdEncoding.DecodeString(raw.Payload); err != nil {
			return logRecord{}, fmt.Errorf("bad base64 payload: %w", err)
		}
	}
	return logRecord{TS: ts.UTC(), Topic: raw.Topic, Payload: payload}, nil
}

// maxLogLine bounds one raw-log line. $description payloads run to tens of KB;
// this leaves ample headroom without letting a corrupt file exhaust memory.
const maxLogLine = 16 << 20

// logReader streams records from raw-log sources in order, counting lines it
// had to skip.
type logReader struct {
	Stdin io.Reader // source for "-"

	Lines     int // non-blank lines read
	Malformed int // lines that were not valid records (skipped)

	last time.Time // timestamp of the previous record, for the order check
}

// each calls fn for every record in sources, in order. It stops at the first
// error fn returns.
func (r *logReader) each(sources []string, fn func(logRecord) error) error {
	for _, src := range sources {
		if src == "-" {
			if r.Stdin == nil {
				return fmt.Errorf("source \"-\" given but no stdin available")
			}
			if err := r.readStream(r.Stdin, "stdin", fn); err != nil {
				return err
			}
			continue
		}
		files, err := expandSource(src)
		if err != nil {
			return err
		}
		for _, f := range files {
			if err := r.readFile(f, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// expandSource turns a source into the files to read: a directory becomes its
// log files in name order (mqttlog names them YYYY-MM-DDTHH, so name order is
// time order); anything else is read as given.
func expandSource(src string) ([]string, error) {
	info, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{src}, nil
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && isLogFileName(e.Name()) {
			files = append(files, filepath.Join(src, e.Name()))
		}
	}
	sort.Strings(files)
	return files, nil
}

func isLogFileName(name string) bool {
	return !strings.HasPrefix(name, ".") &&
		(strings.HasSuffix(name, ".ndjson") || strings.HasSuffix(name, ".ndjson.gz"))
}

func (r *logReader) readFile(path string, fn func(logRecord) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var in io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(f)
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		defer zr.Close()
		in = zr
	}
	return r.readStream(in, path, fn)
}

func (r *logReader) readStream(in io.Reader, name string, fn func(logRecord) error) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64*1024), maxLogLine)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		r.Lines++
		rec, err := parseLogLine(line)
		if err != nil {
			r.Malformed++
			continue
		}
		if rec.TS.Before(r.last) {
			return fmt.Errorf("%s: record at %s is out of order (previous record %s); "+
				"are logs from two loggers mixed in one run?",
				name, rec.TS.Format(time.RFC3339Nano), r.last.Format(time.RFC3339Nano))
		}
		r.last = rec.TS
		if err := fn(rec); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	return nil
}
