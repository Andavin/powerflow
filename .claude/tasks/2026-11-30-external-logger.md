# 2026-11-30 External logger and auto-recovery

Goal: a second raw-MQTT logger on a machine other than the server (any
amd64/arm64 Docker host that can reach the panel; the first one is a small
arm64 board with only SD card storage, ~25 GB free) that the server pulls from
to recover data lost when the server or its loggers are down, then merges
automatically with logging.

## Progress
- ✅ PR #47 (collector `replay` subcommand) merged 2026-12-01 (admin merge
  approved by the user: main requires one review and the author can't
  approve). Two independent reviews' fixes landed first. Collector 5.1.0
  published for amd64 + arm64; production runs :latest and picks it up on its
  next restart (no live-path changes in 5.1.0).
- 🔄 PR #49 (feature/external-logger; #48 was the same work, closed by the branch rename): `external-logger/` compose stack.
  - logger: ghcr.io/andavin/powerflow-mqttlog:0.1.0 (amd64 + arm64),
    KEEP_HOURS=720, MAX_TOTAL_BYTES=12 GiB, FSYNC_SECS=30,
    MQTT_CLIENT_ID=span-mqttlog-external, named volume `logs`.
  - files: caddy:2.10-alpine, volume mounted read-only, ALLOWED_IPS AND
    bearer LOG_TOKEN, serves only hour files, .status.json and a JSON listing
    (`Accept: application/json` on `/`), zstd/gzip in transit, Range works.
  - smoke-test.sh verified locally (inside and --outside modes), byte-exact
    download through gzip, token redacted in Caddy access logs.
  - Not yet deployed (the user does that; no access from here).

## Key decisions
- Not tied to any hardware (user): named "external logger", nothing named
  after a specific board; must work on amd64 and arm64 (both images are
  multi-arch already).
- Pull, not push (user requirement). Caddy instead of custom server code:
  nothing to maintain, read-only mount means it cannot damage the logs.
- No Dockerfile: both images are off the shelf / already published.
  Logger code changes go in mqttlog/ (shared with the server), not a fork.
- Measured: ~12-15 MB per hour uncompressed (~300 MB/day), gzip ~12x. 30
  days uncompressed fits, so gzip-on-close is optional (saves disk; transfer
  is already compressed by Caddy).
- Clock: boards without a battery-backed clock need Docker to wait for NTP.
  README documents systemd-time-wait-sync plus a docker.service drop-in
  (After=time-sync.target) and a LAN NTP source.
- caddy image needs cap_add NET_BIND_SERVICE under cap_drop ALL (file
  capability on the binary, else "exec: operation not permitted").

## Next steps
1. $description availability:
   - 🔄 PR #50 (feature/mqttlog-description-header, mqttlog 0.2.0): every new
     hour file starts with the latest $description per topic, marked
     "snapshot": true with "orig_ts" (user asked for it to be marked and
     stored for each file). replay.py skips the copies. The collector's
     replay needs no change (re-applying an identical description is a
     no-op, like a live reconnect).
   - After merge: bump this stack's MQTTLOG_TAG default to 0.2.0; restart
     the server's loggers (with user approval) so they reconnect, learn the
     descriptions and start copying them.
   - Next PR: collector replay warns/fails when in-window nodes have no
     description. The server's newest
   description is in 2026-11-29T13 (gone ~2026-12-02 13:00Z with 72 h
   retention unless the logger reconnects); a copy is in
   /opt/span-stats/recovery/2026-11-29/raw-wired/.
2. Replay tool: `http://` sources (listing + hour files), carry forward each
   property's last value before the window, skip backlog bursts, "base
   tables" wording.
3. mqttlog (optional now): gzip closed hours (update HOUR_FILE_RE/prune),
   per-file snapshot of last values, wait for NTP in code.
4. Server-side recovery job: detect closed holes, fetch from the external
   logger (fallback to server loggers), replay to staging, validate,
   auto-merge, `recovery_log` table, alert on failure, stage-only switch,
   poll the external logger's status for staleness.

## Gotchas
- Every MQTT client on the panel needs a unique client id.
- `docker compose down -v` does not remove volumes compose didn't create.
