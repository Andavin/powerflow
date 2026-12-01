package main

import (
	"sort"
	"strings"
	"time"
)

// describeTolerance is how far a device's first data may precede its
// $description without being flagged. On a logger reconnect the broker sends
// every retained message in one burst (milliseconds), and a device's values can
// land just ahead of its description; at most this much is collapsed.
const describeTolerance = time.Second

// schemaCoverage records which devices sent data in the replay window before
// any $description said what they are. The panel only publishes $description
// when a client connects, so logs from a long connection may hold none, or
// only one that arrives late (a logger reconnect). Until it arrives, every
// reading waits in the pre-description buffer and collapses into a single row
// per node when it lands; with none at all the panel's readings are never
// written, and with the panel described a child device's rows land in
// unknown_topics.
type schemaCoverage struct {
	parent    string               // "<topic_prefix>/", the level above every device
	described map[string]time.Time // first $description per device
	firstData map[string]time.Time // first property data per device in the window
}

func newSchemaCoverage(topicPrefix string) *schemaCoverage {
	return &schemaCoverage{parent: topicPrefix + "/",
		described: map[string]time.Time{}, firstData: map[string]time.Time{}}
}

// observe notes one logged message, from before the window or inside it.
func (s *schemaCoverage) observe(topic string, ts time.Time, inWindow bool) {
	rest, ok := strings.CutPrefix(topic, s.parent)
	if !ok {
		return
	}
	device, sub, ok := strings.Cut(rest, "/")
	if !ok || device == "" || strings.HasPrefix(device, "$") {
		return
	}
	switch {
	case sub == "$description":
		if _, seen := s.described[device]; !seen {
			s.described[device] = ts
		}
	case inWindow && isPropertyTopic(sub):
		if _, seen := s.firstData[device]; !seen {
			s.firstData[device] = ts
		}
	}
}

// isPropertyTopic reports whether a device sub-topic is "<node>/<property>",
// the only shape the collector turns into rows (see parseTopic): command
// topics ("<node>/<prop>/set"), attributes ("<node>/$name") and device-level
// "$" topics are dropped whatever the schema.
func isPropertyTopic(sub string) bool {
	node, prop, ok := strings.Cut(sub, "/")
	return ok && node != "" && !strings.HasPrefix(node, "$") &&
		prop != "" && !strings.HasPrefix(prop, "$") && !strings.ContainsRune(prop, '/')
}

// missing lists, sorted, the devices whose first data in the window came more
// than describeTolerance before any $description for them.
func (s *schemaCoverage) missing() []string {
	var out []string
	for device, data := range s.firstData {
		if desc, ok := s.described[device]; !ok || desc.Sub(data) > describeTolerance {
			out = append(out, device)
		}
	}
	sort.Strings(out)
	return out
}
