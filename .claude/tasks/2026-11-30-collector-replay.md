# 2026-11-30 — Collector replay from raw MQTT logs

## Goal
A `span-collector replay` subcommand that takes raw MQTT logs in the mqttlog
NDJSON format (this server's loggers, or an external logger's) and writes them into QuestDB at
their original timestamps, without touching a running collector.

## Why now
2026-11-29: host OOM took the collector down for 5h40m (plus two ~9-min holes).
The raw loggers captured ~4h19m of it at full resolution; ~1h40m is truly lost
(energy totals known from counters). `mqttlog/replay.py` republishes over MQTT,
but the collector stamps messages with arrival time, so it cannot backfill.

## Progress
- ✅ PR #47 (merged 2026-12-01 after a second review and a re-check said "merge"): `replay` subcommand — https://github.com/Andavin/powerflow/pull/47
  - 43 new tests (168 total); guards mutation-checked
  - First independent review (2026-11-30): "fix first". Fixed test-first:
    - a rejection that teaches the quarantine nothing (power_usage /
      unknown_topics rows are always sent in full) now fails the replay
      instead of exiting 0 with rows lost;
    - a failed replay prints "write FAILED" (nothing written / may be partially
      written, re-run with --allow-overlap) instead of the success summary;
    - "base tables" replaces "production tables".
    Second review (fix first): the first fix re-judged a stale, already
    healed rejection on an empty final drain; drain now skips empty sends.
    Re-check: merge. Known, non-blocking: a transport timeout on the first
    request prints "nothing was written" though QuestDB may have committed.
    Deliberately NOT changed: applying dropQuarantined to power_usage /
    unknown_topics in the live writer (keeps this PR free of live-path changes).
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

## Nov 29 recovery — MERGED into production 2026-11-30 (owner approved)
- Replayed real data, wired logger, six windows each starting at a reconnect snapshot
  (A 09:07:40.6-09:07:52.2, B 11:33:13.9-11:35:41.39, C1 12:10:22.9-12:15:25,
  C2 12:19:40-12:20:07, C3 12:25:03.6-12:34:57.5, D 13:24:53.3-17:25:56.6, all Z):
  486,541 rows (circuits 323,684; panel_lugs 81,386; power_flows 37,180; power_usage 28,588;
  panel_core 15,482; panel_bess 221).
- 354 estimated `power_usage` rows (period 600000, 15 ten-minute marks 08:50-13:20Z) for the
  99 minutes no logger captured: per node, counter change minus what real + replayed rows
  hold; placed per bucket by the SPAN app's record where available.
- Independent agent verified before the merge: every staged row rebuilt from the raw log
  (0 mismatches), no overlap or key collisions, closure 0.00 Wh on outages 1 and 2.
- After the merge, on production alone: row counts as predicted; `power_flows_1h` refreshed
  (hours 12-16Z now present); 08:00-18:30Z closes at 26,094.1 Wh with +2.4 Wh residual
  (5-second seam at 17:25:56 left unfilled on purpose); 99 minutes remain without
  high-resolution rows.
- Known limits: `power_flows_1h` hours 12 and 13 average 15 and 35 minutes of samples;
  one replayed downstream row at 12:15:22.95 has avg_export_w 43,200 (timestamps compressed
  by a 5 s stall, energy correct); ~31 Wh of Heat Pump energy before 09:00 sits in the 09:00
  bucket because production's own late-stamped rows fill 08:50.
- Scripts, logs, exports: `/opt/span-stats/recovery/2026-11-29/` (second copy on the NAS pool
  at `/mnt/storage/data/span-recovery/2026-11-29`).
- Staging tables still in QuestDB, to drop only with the owner's approval:
  8 x `*_replay_20261129`, `power_usage_est_20261129`, and the obsolete
  `power_usage_recon_20261129`.

## Next steps
1. Drop the staging tables once the owner approves.
2. ✅ PR #47 merged; CI publishes the 5.1.0 image (amd64 + arm64).
3. $description availability:
   - PR #50 (mqttlog 0.2.0): every hour file starts with the latest
     $description per topic, marked "snapshot":true + "orig_ts". Reviewed
     "merge"; CI green; awaiting the owner's OK for an admin merge.
   - This PR (feature/replay-schema-guard): replay names devices with window
     data but no $description in the summary, and --write refuses before
     touching QuestDB unless --allow-missing-schema. Probed: without the
     panel's own description NOTHING is written (readings wait in the
     pre-description buffer); without a child's, its rows go to unknown_topics.
   - PR #51 review: fix first (a late in-window description passed the check;
     broadcast/set/$name topics counted as data). Fixed test-first; re-check
     said merge (real T08 alone refused, T08+T09 writes the full 70,143
     circuit rows). Awaiting the owner's OK for an admin merge.
     Follow-ups (rare, not in real logs): a cleared (empty) panel description
     before the window still counts as described; child data before a late
     panel description is collapsed but only flagged via the panel's own data
     (fix: also flag any device's data before the panel's description).
   - The server's newest description is in 2026-11-29T13 (72 h retention =>
     gone ~2026-12-02 13:00Z). Restarting the server loggers on 0.2.0 makes
     them reconnect and copy descriptions into every file (needs owner OK).
     Stopgap: recovery/2026-11-29/raw-wired/2026-11-29T13.ndjson as first source.
4. Then, per the owner: external logger (PR #49) and automatic recovery (detect a hole, replay the
   external logger's or the server's raw logs into it). Replay needs the mid-stream priming fix first
   (prime all non-energy properties, not only $description) for windows that do not start
   at a reconnect snapshot. Auto-recovery must also skip backlog bursts (stall-end
   timestamps) and start windows at reconnect snapshots, as done by hand here.

## Gotchas
- `docker logs --since` takes local time (MST); filter on ISO timestamps instead.
- No Go on the host: build/test in `golang:1.24-alpine`.
- QuestDB has no row-level DELETE: merged rows are permanent.
- Raw-log backlog bursts carry the stall-end timestamp, not the true one.
- Tests must run in a container (bridge network): a test that falls back to
  the default QuestDB address would otherwise reach production at localhost:9000.
- A mutation check is only valid if the mutant compiles; an unused variable
  makes the build fail and proves nothing.
