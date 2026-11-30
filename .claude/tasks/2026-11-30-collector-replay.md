# 2026-11-30 — Collector replay from raw MQTT logs

## Goal
A `span-collector replay` subcommand that takes raw MQTT logs in the mqttlog
NDJSON format (this server's loggers, or a Pi's) and writes them into QuestDB at
their original timestamps, without touching a running collector.

## Why now
2026-11-29: host OOM took the collector down for 5h40m (plus two ~9-min holes).
The raw loggers captured ~4h19m of it at full resolution; ~1h40m is truly lost
(energy totals known from counters). `mqttlog/replay.py` republishes over MQTT,
but the collector stamps messages with arrival time, so it cannot backfill.

## Progress
- 🔄 PR #47 (draft, feature complete, awaiting review): `replay` subcommand — https://github.com/Andavin/powerflow/pull/47
  - 39 new tests (164 total); guards mutation-checked
  - End-to-end on an isolated QuestDB 10.1.0 with prod schema + real Nov 29 logs:
    423,941 messages replayed for 13:24:46–17:25:56Z; Heat Pump energy equals
    the raw counter delta (4,818.3 Wh); overlap guard and DEDUP idempotency hold
  - Collector bumped to 5.1.0 (image tag comes from `const version`)
  - Fidelity vs live collector (wifi logger, 18:00-19:00Z Nov 29): identical row counts,
    100% of message bursts end in identical state, energy totals equal to 0.0000 Wh.
    Intermediate in-burst rows differ because the live collector handles MQTT messages
    concurrently (SetOrderMatters(false)) and can apply simultaneous messages out of order.
- Follow-ups found during testing:
  - Mid-stream windows only prime $description, so static properties (circuit names,
    breaker ratings) stay null until republished; start windows at a logger reconnect or
    prime all non-energy properties.
  - Summary says "production tables" for unsuffixed tables; should say "base tables".

## Key decisions
- Subcommand of the existing binary (all code is `package main`), so it ships in
  the same image and reuses the real parse/state/energy pipeline.
- Clock injected from each record's `ts`; flush cadence simulated in log time.
- Isolation: no MQTT, no health server, no watchdog, no spool; separate process.
- Dry run by default; `--write` to insert. Overlap guard refuses windows that
  already hold rows. `--table-suffix` writes to staging tables cloned from prod.
- QuestDB column rejections lose a whole table batch, so the replay re-runs with
  the learned quarantine (DEDUP keeps re-sends idempotent).

## Recovery data (do not delete until the backfill is merged)
- `/opt/span-stats/recovery/2026-11-29/` — raw logs 08–18Z (both loggers,
  checksummed), SPAN app CSV exports, scripts, verification-agent outputs.
- `power_usage_recon_20261129` — 858 synthetic rows for the whole 5h40m gap.
  Do NOT merge as-is: ~4h of it is covered by real data in the raw logs.

## Next steps
1. Review and merge PR #47; CI publishes the 5.1.0 image (amd64 + arm64).
2. Replay the clean windows (13:24:46–17:25:56Z first) into staging, validate.
3. Synthetic rows only for the truly lost windows, then validate and merge.

- Strict record ordering, no tolerance: 2M records from both loggers on Nov 29
  never stepped backwards.
- Dry runs do not run the overlap guard; only writes do.

## Gotchas
- `docker logs --since` takes local time (MST); filter on ISO timestamps instead.
- No Go on the host: build/test in `golang:1.24-alpine`.
- QuestDB has no row-level DELETE: merged rows are permanent.
- Raw-log backlog bursts carry the stall-end timestamp, not the true one.
- Tests must run in a container (bridge network): a test that falls back to
  the default QuestDB address would otherwise reach production at localhost:9000.
- A mutation check is only valid if the mutant compiles; an unused variable
  makes the build fail and proves nothing.
