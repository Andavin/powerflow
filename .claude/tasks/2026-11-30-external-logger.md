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
- ✅ PR #49 (merged 2026-12-01, 47524b3; feature/external-logger; #48 was the same work, closed by the branch rename): `external-logger/` compose stack.
  - logger: ghcr.io/andavin/powerflow-mqttlog:0.1.0 (amd64 + arm64),
    KEEP_HOURS=720, MAX_TOTAL_BYTES=12 GiB, FSYNC_SECS=30,
    MQTT_CLIENT_ID=span-mqttlog-external, named volume `logs`.
  - files: caddy:2.10-alpine, volume mounted read-only, ALLOWED_IPS AND
    bearer LOG_TOKEN, serves only hour files, .status.json and a JSON listing
    (`Accept: application/json` on `/`), zstd/gzip in transit, Range works.
  - smoke-test.sh verified locally (inside and --outside modes), byte-exact
    download through gzip, token redacted in Caddy access logs.
  - Not yet deployed (the user does that; no access from here).

- PR #49 independent review (2026-12-01): merge after one fix. Fixed:
  missing ca.pem now stops compose (long bind syntax, create_host_path:
  false) instead of a root-owned directory + crash loop; README states the
  NTP wait is unbounded by design, IPv4-only ALLOWED_IPS, hex tokens.
  Known, accepted: Caddy follows symlinks (only a writer to the volume
  could plant one); the listing shows names of files that cannot be fetched.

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
1. ✅ $description availability (2026-12-01):
   - PR #50 merged: mqttlog 0.2.0 starts every hour file with the latest
     $description per topic ("snapshot":true, "orig_ts").
   - PR #51 merged: collector 5.2.0 replay flags devices whose data comes
     before their $description (1 s tolerance) and refuses --write unless
     --allow-missing-schema. Follow-ups in the collector-replay roadmap.
   - Both server loggers restarted on 0.2.0 at ~10:32Z (with the owner's OK);
     each recorded all 29 descriptions on reconnect. This stack now defaults
     to 0.2.0.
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
