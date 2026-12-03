package main

import (
	"testing"
	"time"
)

const wallConnectorYAML = `
questdb:
  host: questdb
sources:
  - type: tesla-wall-connector
    address: 192.168.0.138
    name: Garage charger
    breaker_rating: 60
`

func TestParseExtConfig_ReadsSourceWithModuleDefaults(t *testing.T) {
	cfg, err := ParseExtConfig([]byte(wallConnectorYAML))
	if err != nil {
		t.Fatalf("ParseExtConfig: %v", err)
	}
	if cfg.QuestDB.Host != "questdb" || cfg.QuestDB.HTTPPort != 9000 {
		t.Errorf("questdb = %s:%d, want questdb:9000 (default port)", cfg.QuestDB.Host, cfg.QuestDB.HTTPPort)
	}
	if len(cfg.Sources) != 1 {
		t.Fatalf("got %d sources, want 1", len(cfg.Sources))
	}
	s := cfg.Sources[0]
	if s.Type != "tesla-wall-connector" || s.Address != "192.168.0.138" || s.Name != "Garage charger" || s.BreakerRating != 60 {
		t.Errorf("source = %+v", s)
	}
	if s.pollInterval != 5*time.Second {
		t.Errorf("poll interval = %s, want the module default 5s", s.pollInterval)
	}
}
