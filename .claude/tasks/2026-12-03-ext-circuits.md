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
- Wall Connector Gen 3 at 192.168.0.138 (fixed), local API
  `/api/1/{version,vitals,lifetime,wifi_status}`, no auth. Wi-Fi weak (-79 dBm).
  Firmware auto-updated 24.44.3 → 26.34.0 on 2026-12-02/03 (added /version fields).
- SPAN `power_flows.site` ≈ SPAN lugs ≈ sum of SPAN circuits: the charger is not in it.

## Progress
- ✅ PR #53 (merged 2026-12-03, f9de989, after review → fixes → re-review "merge" ×2): `span-collector ext` + Wall Connector module + ext tables (collector 5.3.0)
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

- ✅ PR #54 (merged 2026-12-03, 590d1d5, after review → fixes → re-review "merge"): dashboard — extra circuits in the live circuit list / top consumers
  (polled from ext_circuits every 5 s), per-circuit energy and series; Offline pill
  after 2 min without a reading; missing ext tables = no extra circuits.
  - **Whole-home power is NOT changed**: SPAN's `site` already includes the charger
    (2026-12-03T04:30Z: site 17.5 kW vs SPAN circuits/upstream lugs 5.6 kW; the
    11.8 kW gap is the charger at ~48 A). SPAN's grid reading covers the whole
    service, `site` is derived from it. Adding ext circuits would double-count.
  - No hourly view needed (circuit energy reads raw usage tables for every range).
  - Queries verified against the isolated QuestDB.
  - `pnpm lint` is broken on main already (ESLint 10 vs eslint-plugin-react
    `getFilename`); CI doesn't run it. typecheck + vitest are the gates.

- Independent reviews (2026-12-03): both "fix first", all findings fixed test-first.
  - #53: stats failure no longer drops power/energy; ext column types verified at
    startup (fatal on mismatch); duplicate device addresses rejected and circuit ids
    claimed at runtime; reset `session_s` marks a new session; missing key fields
    warned once; halted sources logged once and no longer polled; real charger
    serial replaced by placeholders in tests/docs (it remains in pushed history).
  - #54 blocker: QuestDB 400 messages were truncated JSON, so "table does not exist"
    went unseen and every SPAN circuit history page would 500 on production (no ext
    tables). Client now reports the body's `error` field; SPAN history read first.
    Also: ext list ages offline when QuestDB polls fail; polls can't overlap.
- Live charge test 2026-12-03 20:45–20:52Z (~11 kW): SPAN site − circuits 10.99 kW vs
  charger V×A 11.09 kW (medians); ext_power_usage sum 1,245.3 Wh = session counter
  delta exactly; V×A integral 1.4% below the counter. Historical: site − lugs over
  Dec 2–3 integrates to 20.77 kWh / 6,540 s vs charger lifetime 20,768 Wh / 6,508 s.

- Second re-review round on #53 found a regression from the first fixes (all sources
  halted → process exited → compose restart would trust any device); fixed: serveExt
  stays up until shutdown. Also: session_s reset must be plausible for the energy
  shown; column check skips missing tables and accepts STRING for VARCHAR.
- The real charger serial remains in early #53 branch commits (public repo); kept
  merge commits per the user's rule. Placeholders everywhere at the tip.

- ✅ Images published: collector 5.3.0, dashboard (main 590d1d5).
- ✅ Deployed 2026-12-03 21:26Z by the owner: `powerflow-ext` (collector 5.3.0, pinned
  `${EXT_COLLECTOR_TAG:-5.3.0}`, read_only, cap_drop ALL, 128m, volume `pf-ext-spool`) and
  the new dashboard. Command: `docker compose pull powerflow-ext powerflow &&
  docker compose up -d --no-deps powerflow-ext powerflow`. **`--no-deps` is required**:
  without it `up` recreates questdb (local `questdb:latest` is newer than the running
  image; confirmed with `--dry-run`). QuestDB, the SPAN collector and loggers untouched.
  `config/ext-circuits.yml`: one source, breaker_rating 60 (48 A max draw needs ≥60 A).
- ✅ Tables created by hand before deploy with the collector's exact DDL (captured by
  running the binary against a fake QuestDB); the collector's startup DDL and column
  check were no-ops against them.
- ✅ Backfill (scratchpad scripts, no project code; owner asked for 5 s rows and no
  round-period marker since this is the first data): from SPAN site − upstream lugs at
  5 s, 15 s moving average, scaled per window to the charger's counters.
  - ext_power_usage: 1,639 rows (period 5000) = 26,274.1 Wh = charger lifetime 26,274.
    Windows: Dec 2 20:57Z–Dec 3 05:26Z 15,973.5 Wh; Dec 3 05:53–06:17Z 4,794.5 Wh;
    Dec 3 20:45–21:13Z 5,506.1 Wh. 137 charging minutes vs charger 8,242 s.
  - ext_circuits: 26,780 rows every 5 s from 2026-12-02 08:10Z (install) to 21:21:40Z, plus
    54 idle rows filling the deploy gap to the first live row (21:26:15Z). Power from the
    Wh; voltage = SPAN panel_core voltage_a + voltage_b (panel_core l1/l2_voltage are empty
    since a firmware change); current = W / V (median 48.1 A while charging); lifetime
    energy cumulative, handing off to the live counter (26,274).
  - Not backfilled: wall_connector_vitals / wall_connector_stats (no source for them).
- ✅ Power formula checked on a live charge (2026-12-03 20:45–20:52Z): V×A integrates
  1.4% below session_energy_wh; SPAN site − circuits ≈ charger power.
- Merges: the owner prefers squash merges (decided after #53/#54 landed as merge commits).

## Next
- Confirm in the UI: the charger in Circuits / Stats / its history, and Offline after
  stopping powerflow-ext (data side verified: live rows every 5 s, no gaps since install).
- On unplug: check whether session_energy_wh keeps the total and session_s resets
  (the code handles both; observing it confirms the plausibility guard is enough).
- Breaker size not confirmed by the owner (60 A assumed).
- Pre-existing, not from this work: year-range circuit energy/series queries time out
  at 8 s on production (`power_usage`), found by the #54 reviewer.
