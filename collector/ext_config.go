package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ExtConfig configures `span-collector ext`, which reads loads the SPAN panel
// cannot see (a Tesla Wall Connector on the Tesla Gateway, say) and writes them
// to the ext_* tables as extra circuits. It lives in its own file, separate
// from config.yml, and never touches the SPAN collector's tables.
type ExtConfig struct {
	QuestDB QuestDBConfig     `yaml:"questdb"`
	Logging LoggingConfig     `yaml:"logging"`
	Sources []ExtSourceConfig `yaml:"sources"`
}

// ExtSourceConfig is one device to read. Type picks the module that reads it;
// the module supplies defaults (poll interval) and checks its own settings.
type ExtSourceConfig struct {
	Type    string `yaml:"type"`
	Address string `yaml:"address"`
	// Name is the circuit's display name; the module's default when empty.
	Name string `yaml:"name"`
	// ID overrides the circuit ID derived from the device's serial number, so a
	// replacement unit can continue the old one's history.
	ID string `yaml:"id"`
	// BreakerRating (amps) sizes the energy sanity ceiling; 0 means unknown.
	BreakerRating int    `yaml:"breaker_rating"`
	PollInterval  string `yaml:"poll_interval"`

	pollInterval time.Duration
}

// extModule describes a source type: its defaults and required settings.
type extModule struct {
	defaultPoll  time.Duration
	needsAddress bool
	newSource    func(ExtSourceConfig, *slog.Logger, *extIDClaims) extSource
}

// extModules is the registry of source types, keyed by the config `type`.
var extModules = map[string]extModule{
	"tesla-wall-connector": {
		defaultPoll:  5 * time.Second,
		needsAddress: true,
		newSource: func(c ExtSourceConfig, l *slog.Logger, ids *extIDClaims) extSource {
			return newWallConnectorSource(c, l, ids)
		},
	},
}

// LoadExtConfig reads and parses the ext collector's config file. Unlike the
// SPAN collector's, it is required: without sources there is nothing to do.
func LoadExtConfig(path string) (*ExtConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ext config: %w", err)
	}
	return ParseExtConfig(b)
}

// ParseExtConfig parses the ext collector's YAML, applying the same QuestDB
// defaults as the SPAN collector and each module's defaults.
func ParseExtConfig(data []byte) (*ExtConfig, error) {
	cfg := &ExtConfig{
		QuestDB: QuestDBConfig{
			Host:          "127.0.0.1",
			ILPPort:       9009,
			HTTPPort:      9000,
			CreateTables:  true,
			WriteInterval: "5s",
		},
		Logging: LoggingConfig{Level: "info", Format: "text"},
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	// A mistyped key (adress:) is an error, not a silently ignored setting.
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse ext config: %w", err)
	}

	if err := cfg.QuestDB.resolve(); err != nil {
		return nil, err
	}
	if err := cfg.QuestDB.validate(); err != nil {
		return nil, err
	}
	if len(cfg.Sources) == 0 {
		return nil, fmt.Errorf("ext config lists no sources: add at least one under sources:")
	}

	ids := map[string]bool{}
	addrs := map[string]bool{}
	for i := range cfg.Sources {
		s := &cfg.Sources[i]
		if err := s.resolve(); err != nil {
			return nil, fmt.Errorf("sources[%d]: %w", i, err)
		}
		if s.Address != "" {
			key := s.Type + " " + s.Address
			if addrs[key] {
				return nil, fmt.Errorf("sources[%d]: %s at %s is listed twice; it would be written twice", i, s.Type, s.Address)
			}
			addrs[key] = true
		}
		if s.ID != "" {
			if ids[s.ID] {
				return nil, fmt.Errorf("sources[%d]: duplicate id %q", i, s.ID)
			}
			ids[s.ID] = true
		}
	}
	return cfg, nil
}

// resolve applies the module's defaults and checks the source's settings.
func (s *ExtSourceConfig) resolve() error {
	mod, ok := extModules[s.Type]
	if !ok {
		return fmt.Errorf("unknown type %q (known: %s)", s.Type, knownExtTypes())
	}
	if mod.needsAddress && s.Address == "" {
		return fmt.Errorf("%s: address is required", s.Type)
	}
	if s.BreakerRating < 0 {
		return fmt.Errorf("%s: breaker_rating must be >= 0 amps, got %d", s.Type, s.BreakerRating)
	}
	s.pollInterval = mod.defaultPoll
	if s.PollInterval != "" {
		d, err := time.ParseDuration(s.PollInterval)
		if err != nil {
			return fmt.Errorf("%s: invalid poll_interval %q: %w", s.Type, s.PollInterval, err)
		}
		if d < time.Second {
			return fmt.Errorf("%s: poll_interval must be >= 1s, got %s", s.Type, d)
		}
		s.pollInterval = d
	}
	return nil
}

// knownExtTypes lists the registered source types for error messages.
func knownExtTypes() string {
	names := make([]string, 0, len(extModules))
	for name := range extModules {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
