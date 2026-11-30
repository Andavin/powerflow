package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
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
