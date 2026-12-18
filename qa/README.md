# Telecine QA Homelab Sandbox

Self-contained local homelab sandbox for exercising the real `telecine` binary against protocol-accurate companion services, real `ffmpeg`/`ffprobe` media fixtures, and realistic-scale Radarr, Sonarr, and Prowlarr backup archives with zero internet access.

## Quick Start

```bash
# Build Telecine and run the full sandbox + user journeys script
./qa/run-qa.sh

# Or launch the sandbox directly for interactive / Playwright testing.
# make build-ui embeds the web UI and installs the runner's web dependencies.
make build-ui
go build -o ./bin/telecine ./cmd/telecine
go run ./qa/sandbox --work-dir /tmp/telecine-qa --telecine-bin ./bin/telecine --control-port 19090
```

Telecine runs with `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` set so that its HTTP and HTTPS requests off this machine go to a proxy that refuses them. This covers every client that uses these settings, including Go's default HTTP transport. It does not cover an indexer that a retained database configures with its own HTTP or SOCKS5 proxy: that client goes through the configured proxy, not the sandbox's. The proxy is not a network boundary. For a run that must be strictly offline, isolate the network as well (for example, run the sandbox in a container with no network). Before each start, and each restart, the sandbox turns off every subtitle provider a retained database has enabled, keeping its priority and settings. Enable one again after a restart if a test needs it.

When ready, `qa/sandbox` prints a single `READY {"controlUrl":...}` line to stdout and exposes the control API on `http://127.0.0.1:19090`. The line holds no credentials: read the sandbox's API key and other state from `GET /_qa/state`.

The journeys runner drives an installed Chrome or Chromium; `make build-ui` installs only `playwright-core`, not a browser. It defaults to `/Applications/Google Chrome.app/Contents/MacOS/Google Chrome`, so on Linux or with another install location set `CHROME_PATH` to the browser executable.

`./qa/run-qa.sh` runs `telecine doctor` after every journey. To do the same when you start the sandbox yourself, set both `QA_TELECINE_BIN` and `QA_DATA_DIR` before running the journeys (`QA_CONTROL_URL` points the runner at the sandbox's control API); with neither set, the runner says doctor is off, and setting only one of them is an error:

```bash
QA_CONTROL_URL=http://127.0.0.1:19090 \
QA_TELECINE_BIN=./bin/telecine \
QA_DATA_DIR=/tmp/telecine-qa/config \
  node web/scripts/qa-user-journeys.mjs
```

`QA_DATA_DIR` is the sandbox's Telecine data directory, `<work-dir>/config`. Before each doctor run the runner waits for queued Radarr and Sonarr commands to finish, so an import still writing is not reported as a leftover; if they do not finish within two minutes, the journey fails with that reason instead.

## Components

- **Real `ffmpeg` fixtures**: Generates genuine 640x360 H.264 + AAC `.mkv` files on startup (a 3-second sample fixture plus a stream-copied 11-minute feature fixture that passes Telecine's 600s sample filter).
- **SABnzbd mock** (`127.0.0.1:0`): `/api` supporting `version`, `get_config`, `addurl`, `addfile`, `queue`, `history` (with `limit`), and `delete`.
- **qBittorrent mock** (`127.0.0.1:0`): `/api/v2/auth/login`, `app/version`, `app/preferences`, `torrents/categories`, `torrents/add`, `torrents/info`, `torrents/delete`, `torrents/setCategory`.
- **Newznab + Torznab indexer** (`127.0.0.1:0`): `t=caps`, `t=movie`, `t=tvsearch`, `t=search`, `/dl/*.nzb`, and `/dl/*.torrent` (valid bencoded v1 torrents) for *Dune: Part Two*, *Arrival*, *How to Rob a Bank*, and *Severance* (single episodes + season pack).
- **TMDB + SkyHook metadata server** (`127.0.0.1:0`): Offline search/lookup JSON with locally served SVG posters (`/posters/*.svg`).
- **Chaski webhook receiver** (`127.0.0.1:0`): Records deliveries to `/hooks/telecine`, `/hooks/radarr`, `/hooks/sonarr`.
- **Backup archives** (`<workDir>/backups/{radarr,sonarr,prowlarr}.zip`):
  - `radarr.zip`: 250 movies, 2,000 history rows, 40 TRaSH Custom Formats, quality profiles, naming config, hardlinks enabled, live SAB/qBit/Newznab/Chaski config.
  - `sonarr.zip`: 50 series, 1,000 episodes, 2,000 history rows, 25 Custom Formats, TV naming config, live SAB/qBit/Newznab, and colliding `Chaski` webhook.
  - `prowlarr.zip`: 2 indexers (Newznab + Torznab) pointing at the live sandbox indexer plus tags.

## Control API (`/_qa/*`)

| Endpoint | Purpose |
| --- | --- |
| `GET /_qa/state` | Returns all live service URLs, `apiKey`, `mediaDir`, backup paths, and `telecinePid`. |
| `POST /_qa/sab/advance` | Updates a SABnzbd item (`{status, actionLine?, mbleft?, timeleft?, nzoId?, seasonPack?}`); materializes MKV / season-pack files when `status == "Completed"`. |
| `POST /_qa/qbit/advance` | Updates a qBittorrent item (`{state, hash?}`); materializes MKV files on `uploading`/`pausedUP`. |
| `POST /_qa/manual/drop` | Drops a real MKV into `<mediaDir>/downloads/<subdir>/<filename>`, returning `{folder, path}`. |
| `GET /_qa/webhooks` | Lists recorded Chaski webhook deliveries (`{webhooks: [...]}`). |
| `DELETE /_qa/webhooks` | Clears recorded Chaski webhooks. |
| `POST /_qa/telecine/restart` | Restarts `bin/telecine` on the same `--data-dir` and ports, waiting for `/ping == 200`. Like the first start, it turns off every subtitle provider the database has enabled before Telecine runs; their priority and settings stay. |
| `GET /_qa/files` | Walks `<mediaDir>` and returns `{files: [{relPath, path, size, inode}]}`. |

## Hardened Container Verification

```bash
docker compose -f qa/docker-compose.yml up --build
```

Runs Telecine with `read_only: true`, `mem_limit: 512m`, `user: "1000:1000"`, `cap_drop: [ALL]`, and writable mounts only on `/config`, `/media`, and `/tmp`.
