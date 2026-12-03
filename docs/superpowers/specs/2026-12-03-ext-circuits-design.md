# Extra circuits (non-SPAN loads) — design

2026-12-03. Approved in conversation; this records what was decided.

## Why

A Tesla Wall Connector now hangs off the Tesla Gateway, outside the SPAN panel.
SPAN cannot see it, so Powerflow's whole-home power and per-circuit views miss
it. Future loads outside SPAN (another smart breaker, another panel) have the
same problem. The goal is to show such a load as just another circuit and count
it toward whole-home power, without touching the SPAN collector.

## Goals

- Any load outside SPAN can be added by config, read by a per-type module.
- In Powerflow it looks like another circuit and is part of whole-home power
  (which, for loads behind the Tesla Gateway, SPAN already measures).
- Adding a new source needs a module and a config entry, nothing else: no new
  tables, no dashboard changes.

## Non-goals

- Breaking a circuit down by device (Zigbee plugs and the like). That is a later,
  separate project with its own table and a `parent` column naming the circuit a
  device is on (SPAN or extra). Nothing here may block it: every circuit ID is
  stable and unique across SPAN and extra circuits.
- Home Assistant as a source. Not planned.
- Live config reload. Restart the ext collector to apply changes.

## Anti-goals (failure even if it works)

- Any change to the SPAN collector's behaviour, tables, replay tool or the
  dashboard's staleness checks.
- Rows that pretend to come from the SPAN panel.
- Writing one device's readings under another device's circuit.

## Design

### Process

`span-collector ext -config /config/ext-circuits.yml`: a subcommand of the same
binary, run as its own compose service. It reuses the QuestDB writer (spool,
quarantine, per-table health) and the ILP builder. It never connects to MQTT and
never creates or writes the SPAN tables.

### Config (`config/ext-circuits.yml`)

```yaml
questdb:            # same keys as config.yml's questdb section
  host: questdb
  http_port: 9000
sources:
  - type: tesla-wall-connector     # picks the module
    address: 192.168.0.138         # how to reach it (static IP / hostname)
    name: Tesla Wall Connector     # optional display name
    breaker_rating: 60             # optional; sizes the energy sanity ceiling
    poll_interval: 5s              # optional; module default otherwise
    # id: tesla-wc-<serial>  # optional; normally derived from the serial
```

- Each entry is a device; a device yields one or more circuits.
- Unknown `type`, a missing required setting, an unknown key (typo) or a
  duplicate id stops startup with a clear error.
- No secrets in this file; modules that need credentials read a file or env var.

### Identity

Circuit ID precedence: the device's own serial, else its MAC, else `id:` from
config. Never the IP or the display name. IDs are prefixed by source
(`tesla-wc-<serial>`) so they cannot collide with SPAN's. `id:` overrides the
derived ID, which is how a replacement unit continues the old one's history.

The module re-reads the device's serial periodically. If it differs from the one
seen at startup (the IP now reaches a different device), the source stops
writing and logs the mismatch until restarted.

### Tables

Generic tables mirror the SPAN ones so the dashboard can union them:

- `ext_circuits` mirrors `circuits`: `source`, `device_id` (the device's own
  serial), `circuit_id`, `name` symbols; `active_power` (W, negative while
  consuming, as SPAN), `current` (A), `voltage` (V), `imported_energy` /
  `exported_energy` (lifetime Wh; a load's consumption is `exported_energy`, as
  SPAN), `breaker_rating`. DEDUP on (ts, circuit_id).
- `ext_power_usage` mirrors `power_usage`: `source`, `device_id`, `node_id`,
  `node_type` (`circuit`), `name`; `imported_wh`, `exported_wh`, `period` (ms),
  `avg_import_w`, `avg_export_w`. DEDUP on (ts, node_id). Periods are measured
  between readings, never round (round periods mark backfilled rows).
- Per-source detail tables hold what the generic format can't. For the Wall
  Connector: `wall_connector_vitals` (every poll: car connected, contactor,
  EVSE state, per-leg currents and voltages, grid V/Hz, temperatures, session
  time/energy, alerts) and `wall_connector_stats` (every minute: lifetime
  counters, Wi-Fi signal).

Every column is created with an explicit type at startup, so no first sample can
lock a wrong type.

### Wall Connector module

Local HTTP API, no auth: `/api/1/version` (serial, firmware), `/api/1/vitals`,
`/api/1/lifetime`, `/api/1/wifi_status`. Unknown JSON fields are ignored
(firmware 26.34 added fields to `/version` with no warning).

- Power: `-(grid_v × vehicle_current_a)` W. The unit reports no watts.
  Verify against the energy counter on the first real charge.
- Energy deltas: from `session_energy_wh` (updates live during a charge). A drop
  means a new session; the delta is then the new session's value. The first
  reading after start only sets the baseline. A delta implying more power than
  the breaker can carry (×1.5, or 100 kW with no rating) is dropped and the
  baseline reset, as the SPAN collector does.
- `exported_energy` in `ext_circuits` is the lifetime `energy_wh` counter, for
  reconciliation.
- Unreachable device: log, write nothing, retry next interval.

### Dashboard (separate PR)

Correction found while building (2026-12-03): SPAN's whole-home power
(`power_flows.site`) **already includes** the Wall Connector. During a charge at
2026-12-03T04:30Z, `site` read 17.5 kW while SPAN's circuits (and its upstream
lugs) summed to 5.6 kW; the 11.8 kW difference is the charger at ~48 A. SPAN's
grid reading covers the whole service (Tesla Gateway meter), and `site` is
derived from it. So extra circuits are a **breakdown** of whole-home power, not
an addition to it; adding them would double-count.

- Circuit list and top consumers (live): SPAN circuits plus extra circuits,
  polled from `ext_circuits` every 5 s. Flow (home/grid/solar/battery) untouched.
- Per-circuit energy and per-circuit series: `power_usage` plus
  `ext_power_usage`.
- An extra circuit with no reading for 2 minutes shows as Offline at 0 W; so
  does every extra circuit if the dashboard's own QuestDB poll keeps failing
  for 2 minutes. Polls never overlap.
- A SPAN circuit's history is read from `power_usage` first; `ext_power_usage`
  is read only when that has no rows, so the ext table can't break SPAN pages.
- Extra circuits are never controllable (the relay route already refuses
  anything not SPAN-controllable).
- A missing ext table (ext collector not deployed) means no extra circuits.
- No hourly view is needed: whole-home series are unchanged, and circuit energy
  already reads the raw usage tables for every range.

## Left to the builder

Module internals, table column order, log wording, test layout.
