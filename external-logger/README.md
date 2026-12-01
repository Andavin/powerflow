# External logger

A second raw-MQTT logger for the SPAN panel, on a machine other than the
server: a small board, a spare PC, anything that runs Docker (amd64 or arm64)
and can reach the panel. If the server goes down, this machine keeps
recording, and the server pulls the missing hours back afterwards and replays
them into QuestDB.

```
 SPAN panel ──MQTT──▶ logger ──▶ [logs volume] ──read-only──▶ files (Caddy) ◀──HTTP── server
                      └──────────── external machine ──────────────┘                  pulls
```

- **logger**: the same `powerflow-mqttlog` image the server runs (published
  for amd64 and arm64). It writes every message to hourly files
  `YYYY-MM-DDTHH.ndjson` and keeps 30 days.
- **files**: Caddy serving those files read-only. A request must come from an
  address in `ALLOWED_IPS` **and** carry the token. Only hour files, the
  logger's `.status.json` and the directory listing are served.

Nothing on the external machine pushes anything: the server asks, it answers.

## Setup

1. **OS and Docker.** Use a 64-bit OS (`uname -m` prints `x86_64` or
   `aarch64`) and install Docker Engine with the compose plugin
   ([Docker's install guide](https://docs.docker.com/engine/install/)). Give
   the machine a fixed address (e.g. a DHCP reservation): the server allows
   and reaches it by address.
2. **Copy this directory** to the machine, e.g. from the server:
   `scp -r external-logger <user>@<logger-address>:~/`
3. **Fill in `.env`**: `cp .env.example .env`, then set the panel's hostname
   and address, the MQTT username and password (same as the server's
   `config/config.yml`), a token from `openssl rand -hex 32`, and the server's
   IPv4 address in `ALLOWED_IPS`. Keep `chmod 600 .env`. The server must
   connect over IPv4: Docker hands IPv6 and localhost connections to Caddy as
   its own gateway address, so never add the Docker subnet or a broad private
   range to `ALLOWED_IPS`.
4. **Copy the panel CA** from the server's `config/ca.pem` to `./ca.pem`.
5. **Clock**: if the machine has no battery-backed clock, see below.
6. **Start it**: `docker compose up -d`, then `docker compose ps`. Both
   services turn `healthy` within about a minute once the logger reaches the
   panel. Compose refuses to start if `ca.pem` is missing.

`.env` and `ca.pem` are git-ignored; never commit them.

### Clock

Many single-board computers have no battery-backed clock. After a power cut
they boot with the time last saved until NTP syncs, and anything logged in
that window gets wrong timestamps. On such a machine, make Docker wait for a
synced clock:

```sh
sudo systemctl enable systemd-time-wait-sync
sudo mkdir -p /etc/systemd/system/docker.service.d
printf '[Unit]\nAfter=time-sync.target\nWants=time-sync.target\n' |
  sudo tee /etc/systemd/system/docker.service.d/wait-for-time.conf
sudo systemctl daemon-reload
```

Docker then starts only once the clock is synced. There is deliberately no
time limit: if no time source answers, the logger waits rather than record
with wrong timestamps, so after a power cut with the internet also down it
records nothing until a time source is reachable. To avoid that, point
`systemd-timesyncd` at a time source on your LAN (`NTP=` in
`/etc/systemd/timesyncd.conf`) and confirm it answers with
`timedatectl timesync-status`; many consumer routers do not serve NTP.

## Checking it

On the external machine:

```sh
docker compose ps                 # both healthy
docker compose logs -f logger     # a heartbeat line every minute
docker compose logs -f files      # one line per request
```

From the server, the smoke test checks every access rule (token required,
nothing but log files served, compression on):

```sh
LOG_TOKEN=<token> ./smoke-test.sh http://<logger-address>:8080
```

Run it with `--outside` from any other machine to check that requests from
addresses not in `ALLOWED_IPS` are refused even with the token.

## Fetching logs

All requests send `Authorization: Bearer <token>`.

| Request | Returns |
| --- | --- |
| `GET /` with `Accept: application/json` | listing: name, size, mod_time of each file |
| `GET /2026-11-29T13.ndjson` | one hour of messages (gzip in transit if asked) |
| `GET /.status.json` | logger health: connected, last message time, disk use |

Range requests work, so the hour being written can be fetched incrementally.
For example:

```sh
curl -fsS --compressed -H "Authorization: Bearer $LOG_TOKEN" \
  -o 2026-11-29T13.ndjson http://<logger-address>:8080/2026-11-29T13.ndjson
```

Each file is the standard mqttlog format the collector's `replay` subcommand
reads (see `collector/README.md`). Every file starts with a copy of each
device's latest `$description` (marked `"snapshot":true`), so any single hour
can be replayed on its own.

## Storage

- An hour is about 12-15 MB, so 30 days (`KEEP_HOURS=720`) is about 9 GB. A
  12 GiB byte cap (`MAX_TOTAL_BYTES`) is the backstop.
- Logs live in the `logs` named volume under `/var/lib/docker`. Never move
  them to `/tmp`, which is RAM on many distributions.
- `FSYNC_SECS=30` syncs to disk every 30 s rather than every second, which
  spares flash storage such as an SD card. Each message still reaches the
  kernel immediately, so a crash or restart loses nothing; only a power cut
  can lose up to the last 30 s.
- Container logs are capped at 30 MB per service.

## Updating

```sh
docker compose pull && docker compose up -d
```

Image versions are pinned in `compose.yml` and can be overridden with
`MQTTLOG_TAG` and `CADDY_TAG` in `.env`.
