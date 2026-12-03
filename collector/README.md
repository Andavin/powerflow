# Powerflow Collector

A small, dependency-light Go service that subscribes to a **SPAN smart panel's
MQTT feed** (Homie 5.0 convention), snapshots the panel state, and writes
structured time-series data to **QuestDB**. It is the ingestion half of the
stack: the Powerflow dashboard (this repository's root) reads the QuestDB
tables this collector produces.

> [!NOTE]
> **Meant to run on a private network.** This connects to a panel-local MQTT
> broker and a local QuestDB; it is not hardened for public-internet exposure.
>
> **Written with AI.** This codebase was authored largely with AI assistance
> (Claude Code). It's a personal project — review it before relying on it.

## How it works

```
SPAN panel ──MQTT/TLS (Homie 5.0)──▶ collector ──ILP-over-HTTP──▶ QuestDB ──▶ powerflow
```

1. **Subscribe.** On connect (and every reconnect — the panel rotates its TLS
   cert daily and force-disconnects), the collector subscribes to
   `ebus/5/<panel-serial>/#` and routes every property update into an in-memory
   `State`.
2. **Describe first.** Property updates that arrive before the Homie
   `$description` are buffered and replayed once it loads, so every column's
   QuestDB type is locked from the panel's declared datatype rather than guessed.
3. **Flush.** On a timer (`write_interval`, default 5s) the buffered node
   snapshots are written to QuestDB over ILP-on-HTTP (per-row error isolation),
   and per-circuit energy deltas are computed and written.

### Energy deltas & spike protection

The panel publishes **cumulative** `imported-energy` / `exported-energy`
registers per circuit. The collector turns them into per-interval deltas
(`power_usage` table). Two guards keep a transient bad reading from becoming a
huge fake spike:

- **Baseline preservation.** A reading that goes *backwards* is treated as a
  transient glitch (e.g. a retained `0` republished on reboot) and the baseline
  is **preserved** — it is only rebased once the low value persists across
  several readings (a genuine counter reset). This stops a momentary dip from
  poisoning the baseline and making the recovery reading a lifetime-sized delta.
- **Power ceiling.** Any delta whose implied average power exceeds a plausible
  bound (per-circuit from `breaker-rating`, else a whole-panel fallback) is
  rejected and the baseline rebased, rather than emitted.

## QuestDB schema (compatibility contract)

The Powerflow dashboard (this repository's root) queries these tables.
**Renaming a table/column or changing a pinned type is a breaking change** —
keep them stable.

| Table          | Key columns consumed downstream |
|----------------|---------------------------------|
| `power_flows`  | `device_id, ts, site, grid, pv, battery` |
| `panel_bess`   | `device_id, ts, soc, soe, grid_state, connected` |
| `circuits`     | `device_id, ts, circuit_id, name, active_power, relay, space, breaker_rating, sheddable, always_on` (plus cumulative `imported_energy` / `exported_energy`) |
| `power_usage`  | `device_id, ts, node_id, node_type, name, imported_wh, exported_wh` (`exported_wh` is a circuit's consumption) |
| `panel_core`, `panel_lugs`, `panel_pcs`, `unknown_topics` | additional panel data / diagnostics |
| `ext_circuits`, `ext_power_usage` | extra circuits outside SPAN, written by `span-collector ext` (see [Extra circuits](#extra-circuits-loads-outside-span)); same columns and sign conventions as `circuits` / `power_usage`, plus `source` |

All tables are `PARTITION BY DAY … WAL` with `DEDUP UPSERT KEYS(ts, …)`. A subset
of columns is **type-pinned** in [`columns.go`](./columns.go) so a firmware
change to the panel's declared datatype can't poison a locked QuestDB column.

The collector also creates an **hourly materialized view** `power_flows_1h`
(QuestDB maintains it incrementally). The dashboard reads it for long-range
(week/month/year) charts, scanning a few thousand pre-aggregated rows instead of
millions of raw ones. It stores per-hour averages, sign-split component sums, and
the sample count, so coarser buckets re-aggregate with an exact count-weighted
average.

## Configuration

Config is YAML (default path `/config/config.yml`, optional). It's the **shared
stack config** — the same file the Powerflow web app reads — so the collector
uses the `mqtt` / `span` / `questdb` sections and ignores the web-only
`powerflow` section. See [`config/config.example.yml`](../config/config.example.yml)
at the repository root. Run `span-collector -init` to scaffold a starter file.

If the file is missing the collector runs entirely from built-in defaults plus
`SPAN_*` environment overrides (see below), so it can run with no file at all.

| Key | Meaning |
|-----|---------|
| `mqtt.server` / `port` / `ca_cert` | Panel MQTT broker (TLS when `ca_cert` set) |
| `span.device_id` | Your panel's serial (the MQTT topic segment) |
| `span.readiness_grace` | How long to wait for all of a node's described properties before flushing its first row |
| `questdb.host` / `http_port` | QuestDB (DDL + ILP-on-HTTP ingestion) |
| `questdb.write_interval` | Flush cadence |
| `questdb.spool_dir` | Disk-overflow dir for the retry spool (empty = memory only) |
| `questdb.spool_mem_cap` / `spool_file_cap` | Retry-spool memory / disk caps, binary sizes (default `32MiB` / `256MiB`) |
| `health.port` | Port for `GET /healthz` (0 disables) |
| `health.alert_webhook` | Optional URL POSTed on degrade/recovery (e.g. an `ntfy.sh` topic) |

All keys can also be set via `SPAN_*` environment variables (e.g.
`SPAN_DEVICE_ID`, `SPAN_HEALTH_PORT`), which override the file. Secrets
(`config.yml`, `ca.pem`) are gitignored and never committed.

## Resilience

The collector is built so a single bad message or a QuestDB hiccup can't silently
stop ingestion:

- **Ingress filtering** — command/attribute sub-topics (`.../relay/set`) are
  ignored, both by a narrowed `+/+` subscription and by `parseTopic`; only valid
  single-segment properties become columns.
- **Self-heal** — if QuestDB rejects a column (invalid name, or a type mismatch
  on an unpinned column), the collector quarantines just that column and keeps
  writing the rest of the table, instead of re-sending the poison every flush.
- **Retry spool** — batches that fail to send during a QuestDB outage are
  retained (in memory, overflowing to `questdb.spool_dir` on disk) and replayed
  when it returns, so a restart/blip doesn't lose data. DEDUP makes replay safe.
  A graceful shutdown flushes the in-memory backlog to `spool_dir` too, so a
  restart *during* an outage replays it rather than losing it (needs a
  `spool_dir` on a mounted volume; lower `spool_mem_cap` to persist sooner).
- **Watchdog** — the process exits for a supervisor restart on total MQTT
  silence *or* a table that keeps rejecting writes, so a stall self-recovers.
- **`/healthz`** — reports per-table last-write and rejection streaks (200/503);
  point an uptime monitor at it, or set `health.alert_webhook` for a push.

## Running

The collector runs as part of the full stack from the repository-root
[`compose.yml`](../compose.yml) (QuestDB + collector + web app), pulling the
published image `ghcr.io/andavin/powerflow-collector`:

```bash
docker compose up -d          # from the repository root
```

Configuration is the shared `config/config.yml` and the panel `ca.pem`, mounted
into `/config` (see the root README's Deploy section). To run just the binary
outside Docker, point `-config` at a local file: `go run . -config ./config.yml`.

## Replaying raw MQTT logs

`span-collector replay` loads raw MQTT logs written by [`mqttlog`](../mqttlog)
back into QuestDB **at the time each message was originally received**. It is
the recovery path for when the collector was down but a logger kept recording,
whether on this host or on another machine (an external logger). The messages go through
the collector's own parsing, state and energy code with the clock set to each
record's timestamp, so the rows are the ones the collector would have written.

It is a separate, short-lived process and leaves a running collector alone: no
MQTT connection, no health server, no watchdog, and no retry spool.

**Input** is the mqttlog format: JSON Lines, one message per line, stamped with
the logger's receive time (`"enc":"base64"` marks a payload that isn't UTF-8):

```json
{"ts":"2026-11-29T13:24:47.123456Z","topic":"ebus/5/<panel>/core/voltage","payload":"120.5"}
```

Since mqttlog 0.2.0 each hour file starts with a copy of the latest
`$description` per device, marked `"snapshot":true` with the original receive
time in `"orig_ts"`. Replay uses them like any other description, so every file
carries its own schema.

A source can be a directory of hour files (`YYYY-MM-DDTHH.ndjson`, optionally
`.gz`), individual files, or `-` for stdin. Records must be in time order, so
give one logger's files per run.

```bash
# Dry run (the default): coverage, plus the rows it would write per table
docker compose run --rm --no-deps -v /path/to/logs:/log:ro powerflow-collector \
  replay --from 2026-11-29T13:24:46Z --to 2026-11-29T17:25:56Z /log

# Write into staging tables, validate, then merge
docker compose run --rm --no-deps -v /path/to/logs:/log:ro powerflow-collector \
  replay --write --table-suffix _replay \
  --from 2026-11-29T13:24:46Z --to 2026-11-29T17:25:56Z /log

# Logs that live on another machine
ssh logger-host 'cat /log/2026-11-29T1[3-7].ndjson' | docker compose run --rm --no-deps -T powerflow-collector \
  replay --from 2026-11-29T13:24:46Z --to 2026-11-29T17:25:56Z -
```

| Flag | Meaning |
|---|---|
| `--from`, `--to` | Required. The window `[from, to)` in RFC 3339 |
| `--write` | Insert. Without it nothing is written |
| `--table-suffix _x` | Write to staging tables `<table>_x`, cloned from the base tables' schema |
| `--allow-overlap` | Write even if the target tables already hold rows in the window |
| `--allow-missing-schema` | Write even if devices sent data with no `$description` |
| `--config`, `--questdb-host`, `--questdb-port` | Where QuestDB is and which panel (`span.device_id`) the logs belong to |

What it guards against:

- **Double counting.** It refuses to write into a window that already holds
  rows, and names the tables. Replayed rows carry the logger's receive time, not
  the collector's, so they would sit beside existing rows rather than replace them.
- **Missing schema.** A window that starts mid-stream is primed with the latest
  `$description` from before `--from`. A device that sent data in the window
  before its description was known (allowing 1 s for a reconnect burst) is named
  in the summary, and `--write` refuses before touching QuestDB. Until the
  panel's description arrives, every reading waits in a buffer and collapses
  into one row per node when it lands, or is lost if it never does; with the
  panel described, a device lacking its own lands in `unknown_topics`. Logs older
  than mqttlog 0.2.0 hold descriptions only after a logger reconnect, so give an
  earlier file that has them as the first source.
- **Rejected columns.** If QuestDB rejects a column, the window is replayed again
  without it (DEDUP makes re-sending idempotent). A rejection that dropping a
  column can't fix fails the run: QuestDB names no column, or names one that
  is never dropped (any `power_usage` or `unknown_topics` column, whose rows
  are always sent in full, or a tag such as `device_id` or `direction`).
- **Stalls.** The summary's largest gap shows where the logger itself stalled.
  After a stall, the logger's backlog arrives stamped with the time the stall
  ended, so choose windows where the logger was healthy.

QuestDB has no row-level delete, so validate a staging replay before merging it
(for example `INSERT INTO power_usage SELECT * FROM power_usage_replay`).

## Extra circuits (loads outside SPAN)

`span-collector ext` reads loads the SPAN panel cannot see, such as a Tesla Wall
Connector on the Tesla Gateway, and writes them as extra circuits. It is its own
process (its own compose service) and never connects to MQTT or writes a SPAN
table, so the SPAN collector, the replay tool and the dashboard's staleness
checks are unaffected by it.

```bash
span-collector ext -config /config/ext-circuits.yml
```

**Config:** [`config/ext-circuits.example.yml`](../config/ext-circuits.example.yml).
Each entry under `sources:` is one device; `type` picks the module that reads it.
An unknown type, a missing setting, a mistyped key or a duplicate `id` stops
startup with an error. Changes apply on restart.

**Tables** (created with explicit column types at startup):

| Table | What it holds |
|-------|---------------|
| `ext_circuits` | One row per reading: `source`, `device_id` (the device's serial), `circuit_id`, `name`, `active_power` (W, negative while consuming), `current`, `voltage`, lifetime `imported_energy` / `exported_energy` (Wh), `breaker_rating` |
| `ext_power_usage` | Energy deltas like `power_usage`: `exported_wh` is consumption; `period` is the real time between the two readings |
| `wall_connector_vitals` | Every poll: car connected, contactor, EVSE state, per-leg currents and voltages, grid V/Hz, temperatures, session time and energy, alerts |
| `wall_connector_stats` | About once a minute: lifetime counters (energy, charge starts, charging time, ...), Wi-Fi signal, firmware |

**Circuit IDs** are stable and never collide with SPAN's: the device's serial
with a source prefix (`tesla-wc-<serial>`), or `id:` from the config. On every
poll the module checks the serial; if the address starts answering with another
device's serial, or two sources resolve to the same circuit id, that source
stops (logged once as stopped) until the config is fixed and the collector
restarted, so one device's readings never land in another's history. Listing
the same device address twice fails startup.

**Startup checks** the ext tables' live column types against their definitions
and refuses to start on a mismatch (naming the column), since QuestDB would
otherwise reject that table's rows on every flush.

**Energy** follows the SPAN collector's rules: the first reading after start only
sets the baseline, idle periods write no row, and a delta implying more power
than the breaker can carry (×1.5, or 100 kW without a `breaker_rating`) is
dropped. Missed polls (weak Wi-Fi) lose nothing: the next reading's delta covers
the gap. A gap longer than 5 minutes is not bridged; the baseline restarts and
the lifetime counter in the detail table allows a backfill.

**Tesla Wall Connector (Gen 3)** — `type: tesla-wall-connector`, `address:`
required. Reads the charger's local API (`/api/1/version`, `vitals`, `lifetime`,
`wifi_status`; no login). Power is `grid_v × vehicle_current_a` (the charger
reports no watts); energy deltas come from `session_energy_wh`, which updates
live during a charge and restarts with each session (a reset `session_s` also
marks a new session). Lifetime counters and Wi-Fi are read once a minute; if that
read fails, power and energy are still written and the stats are retried a minute
later. If a firmware update renames a field the circuit rows need, that is logged
once. Give the charger a fixed IP.

**Adding a module:** register the type in `extModules` (`ext_config.go`) with its
default poll interval and a constructor returning an `extSource`; write
`ext_circuits` / `ext_power_usage` rows with `buildExtCircuitLine` /
`buildExtUsageLine` and put anything else in the module's own detail table in
`extTables` (`ext_schema.go`).

## Development

```bash
go build ./...
go vet ./...
go test ./...
```

The code is plain Go with only `paho.mqtt.golang` and `yaml.v3` as
dependencies; all SQL/ILP building and parsing is unit-tested.

## License

[Apache 2.0](../LICENSE) — covers this whole repository.
