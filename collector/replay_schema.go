package main

import (
	"sort"
	"strings"
)

// schemaCoverage records which devices sent data in the replay window without
// any $description, before or inside the window, to say what they are. The
// panel only publishes $description when a client connects, so logs from a
// long connection may hold none. Replayed without one, the panel's readings
// are never written (they wait for a schema), and a child device's rows land
// in unknown_topics.
type schemaCoverage struct {
	parent    string          // "<topic_prefix>/", the level above every device
	described map[string]bool // devices with a $description seen so far
	data      map[string]bool // devices that sent property data in the window
}

func newSchemaCoverage(topicPrefix string) *schemaCoverage {
	return &schemaCoverage{parent: topicPrefix + "/", described: map[string]bool{}, data: map[string]bool{}}
}

// observe notes one logged message, from before the window or inside it.
func (s *schemaCoverage) observe(topic string, inWindow bool) {
	rest, ok := strings.CutPrefix(topic, s.parent)
	if !ok {
		return
	}
	device, sub, ok := strings.Cut(rest, "/")
	if !ok || device == "" {
		return
	}
	switch {
	case sub == "$description":
		s.described[device] = true
	case inWindow && !strings.HasPrefix(sub, "$"):
		s.data[device] = true
	}
}

// missing lists, sorted, the devices that sent data in the window but never a
// $description.
func (s *schemaCoverage) missing() []string {
	var out []string
	for device := range s.data {
		if !s.described[device] {
			out = append(out, device)
		}
	}
	sort.Strings(out)
	return out
}
