package main

import (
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
