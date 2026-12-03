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
- 🔄 PR 1: `span-collector ext` + Wall Connector module + ext tables

## Next
- PR 2: dashboard merge (circuits, energy, series, whole-home, hourly view)
- PR 3: compose service + deploy (pin the image tag; never recreate the SPAN collector)
- On the first real charge: check power formula and whether SPAN battery/grid see the charger
