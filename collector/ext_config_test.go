package main

import (
	"strings"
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

func TestParseExtConfig_RejectsBadConfig(t *testing.T) {
	cases := map[string]struct{ yaml, want string }{
		"unknown type": {`
sources:
  - type: toaster
    address: 1.2.3.4
`, `unknown type "toaster"`},
		"missing address": {`
sources:
  - type: tesla-wall-connector
`, "address is required"},
		"typo in a key": {`
sources:
  - type: tesla-wall-connector
    adress: 1.2.3.4
`, "adress"},
		"no sources": {`
questdb:
  host: questdb
`, "no sources"},
		"bad poll interval": {`
sources:
  - type: tesla-wall-connector
    address: 1.2.3.4
    poll_interval: soon
`, "poll_interval"},
		"too-fast poll interval": {`
sources:
  - type: tesla-wall-connector
    address: 1.2.3.4
    poll_interval: 100ms
`, "poll_interval"},
		"duplicate id": {`
sources:
  - type: tesla-wall-connector
    address: 1.2.3.4
    id: charger
  - type: tesla-wall-connector
    address: 1.2.3.5
    id: charger
`, `duplicate id "charger"`},
		"same device listed twice": {`
sources:
  - type: tesla-wall-connector
    address: 1.2.3.4
  - type: tesla-wall-connector
    address: 1.2.3.4
`, `1.2.3.4 is listed twice`},
		"negative breaker rating": {`
sources:
  - type: tesla-wall-connector
    address: 1.2.3.4
    breaker_rating: -1
`, "breaker_rating"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseExtConfig([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}
