# 2026-12-03 — Extra circuits (Tesla Wall Connector first)

## Goal
Show loads outside SPAN (first: the Tesla Wall Connector on the Tesla Gateway)
as ordinary circuits in Powerflow, counted in whole-home power, without touching
the SPAN collector. Design: docs/superpowers/specs/2026-12-03-ext-circuits-design.md

## Key decisions (user-approved 2026-12-03)
- Generic `ext_circuits` / `ext_power_usage` tables mirroring `circuits` /
  `power_usage`, plus per-source detail tables. Not the SPAN tables: those would
  break the replay overlap guard, mask SPAN outages in the freshness check, and
  require faking SPAN's device_id.
- Configurable sources in `config/ext-circuits.yml`; `type` picks the module;
  IP address is fine for reaching a device (the charger has a fixed IP now).
- IDs: device serial > MAC > config `id`; never IP or name; `id:` override keeps
  history across a hardware replacement.
- Device breakdowns (Zigbee plugs) are a later project: own table with a `parent`
  column. No Home Assistant.

## Facts
- Wall Connector Gen 3 at 192.168.0.138 (fixed), serial E4A25004000068, local API
  `/api/1/{version,vitals,lifetime,wifi_status}`, no auth. Wi-Fi weak (-79 dBm).
  Firmware auto-updated 24.44.3 → 26.34.0 on 2026-12-02/03 (added /version fields).
- SPAN `power_flows.site` ≈ SPAN lugs ≈ sum of SPAN circuits: the charger is not in it.

## Progress
- 🔄 PR 1: `span-collector ext` + Wall Connector module + ext tables (collector 5.3.0)
  - TDD, 20+ new tests; full suite passes with -race (golang:1.24 via docker; no local Go)
  - Live run against the real charger into an isolated QuestDB (127.0.0.1:19000,
    container qdb-ext-e2e): all four tables written with explicit types; ~5 s cadence;
    stats once a minute. Found and fixed: idle power written as -0.
  - Energy: deltas from session_energy_wh; period = real time between received
    readings (missed polls bridged); gaps > 5 min not bridged (baseline restarts,
    lifetime counter in wall_connector_stats allows a backfill). User asked for this
    on 2026-12-03 because the charger's Wi-Fi is weak. SPAN collector has no gap cap,
    only the power ceiling.
  - Gotcha: build e2e binaries into the scratchpad, not collector/ (only
    `span-collector` is gitignored; a binary got committed once and was amended out).

## Next
- PR 2: dashboard merge (circuits, energy, series, whole-home, hourly view)
- PR 3: compose service + deploy (pin the image tag; never recreate the SPAN collector)
- On the first real charge: check power formula and whether SPAN battery/grid see the charger
