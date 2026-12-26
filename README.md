# Telecine

Single-binary Go media manager unifying movie management (Radarr `/api/v3`), TV series management (Sonarr `/api/v3`), and multi-indexer orchestration (Prowlarr `/api/v1` + Torznab proxy) with an embedded SvelteKit web UI and pure-Go SQLite storage.

## Features

- **Single static binary (`CGO_ENABLED=0`):** ~20 MB binary, ~25 MB idle RSS, zero `.NET` runtime, pure-Go SQLite (`WAL`, foreign keys, pinned read pool). Only external runtime dependency is `ffprobe` for MediaInfo probing.
- **Movies & TV series in one app:**
  - Movie parser, TV episode/season-pack/daily/anime parser (`dlclark/regexp2` with 250 ms backtracking timeouts), Custom Formats engine, file/folder organizer, and decision/prioritization engine.
  - Crash-safe file importer using `.telecine.tmp` atomic hardlinks (`EXDEV` copy fallback), symlink containment & traversal guards, `ffprobe` HDR/Atmos/language detection, sidecar subtitles, and DB-transaction-first Recycle Bin upgrades.
  - Zero-key default metadata via `api.radarr.video/v1` (movies) and `skyhook.sonarr.tv/v1/tvdb` (TV), with optional direct TMDB v3 API key support and adaptive SQLite caching (`ETag` 304).
- **Built-in indexer hub (Prowlarr-style):**
  - Parallel multi-indexer search (`movie`, `tvsearch`, `search`), tag-based **HTTP**, pure-Go **SOCKS5**, and **FlareSolverr** proxies, per-indexer query/grab/failure/latency telemetry in SQLite, and a built-in Torznab XML proxy at `/prowlarr/all/api` and `/prowlarr/{id}/api`.
- **Download clients & notifications:**
  - Native clients for qBittorrent, Transmission, SABnzbd, NZBGet, and Blackhole with separate movie and TV categories.
  - Notifiers for Webhook, Discord, Apprise, Plex, Jellyfin, and shell-free Custom Scripts (`radarr_*`, `sonarr_*`, and `telecine_*` environment variables).
- **Automation scheduler:**
  - Built-in periodic `RssSync` (15m), `RefreshMonitoredDownloads` (1m), `RefreshMovie` (12h), `RefreshSeries` (12h), and `Housekeeping` (24h).
- **Ecosystem API compatibility:**
  - Compatible with Recyclarr (Radarr & Sonarr templates), Overseerr/Jellyseerr, Bazarr, and Prowlarr sync.
  - Serves Radarr on `/api/v3/*` and `/radarr/api/v3/*`, Sonarr on `/sonarr/api/v3/*` (and optional dedicated port via `TELECINE_SONARR_PORT=8989`), and Prowlarr on `/prowlarr/api/v1/*`.
- **Browser Forms auth + API keys:**
  - Sign in to the web UI with username and password (PBKDF2-SHA256 + `HttpOnly` signed session cookie), configure credentials on first visit or via environment variables, or use `external`/`none` behind an auth proxy. `X-Api-Key` / `?apikey=` remains active for API clients.
- **One-step migration:**
  - Idempotent offline backup `.zip` / SQLite DB and live API importers for Radarr, Sonarr, Prowlarr, and Bazarr — via CLI (`telecine import-radarr`, `import-sonarr`, `import-prowlarr`, `import-bazarr`) or drag-and-drop upload in `/migration`.

## Supported platforms

| OS | Architectures | Status |
|---|---|---|
| Linux | amd64, arm64 | Supported (release binaries and container images) |
| macOS | amd64, arm64 | Supported (release binaries) |
| Windows, BSDs, others | | Not supported; the build fails at compile time |

CI builds and tests every change on Linux and macOS.

### File permissions

Telecine changes library files through a journal that moves each file into a private hold beside it before removing or recycling it. To delete, recycle, rename or replace a file, the service needs read, write and search access to the folder that holds it, and write and search access to every folder it removes files from. Deleting a folder also needs read and search access to every folder below it, to walk the tree; an empty folder itself need not be writable. Recycling a file also needs read access to the file itself, which the journal reads to verify or copy it, and read, write and search access to the folder it goes to in the recycle bin, or to its nearest existing folder there, in which the journal makes the bin folders it needs; the journal flushes that folder, which takes read access. Folders the journal only passes through on the way to the bin need search access alone. Deleting or recycling a file or folder marked immutable or append-only (`chattr +i`/`+a` on Linux, `chflags uchg`/`uappnd` on macOS), or deleting such a subtitle, is refused before anything changes; other changes to such a file are not checked in advance and fail when the journal tries to move it. A network filesystem such as NFS may not report a flag set on the server; Telecine then finds out only when the removal fails, after the catalog entry is gone. Writing a subtitle also needs the library filesystem to support either a no-replace rename (`renameat2` on Linux, `renameatx_np` on macOS) or hard links, so a subtitle never replaces a file it did not check; on a filesystem with neither, the download is refused with an error that says so.

## Quick Start

### Docker

Container images follow [home-operations/containers](https://github.com/home-operations/containers) conventions: rootless (`nobody:nogroup`), `catatonit` PID 1, `readOnlyRootFilesystem`-safe, `/config` volume, and `linux/amd64` + `linux/arm64`.

```bash
docker run -d \
  --name telecine \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid \
  --user 1000:1000 \
  --cap-drop=ALL \
  --security-opt=no-new-privileges \
  -p 8080:8080 \
  -p 8989:8989 \
  -e TZ=UTC \
  -e TELECINE_SONARR_PORT=8989 \
  -v /path/to/config:/config \
  -v /path/to/media:/media \
  ghcr.io/nklmilojevic/telecine:latest
```

Open `http://localhost:8080` to create your admin account on first launch (or pre-seed `TELECINE_AUTH_USERNAME` and `TELECINE_AUTH_PASSWORD`).

### Standalone Binary

Download a release binary from [GitHub Releases](https://github.com/nklmilojevic/telecine/releases) or build from source:

```bash
telecine serve --data-dir ./data --host 0.0.0.0 --port 8080
```

## Configuration

Telecine reads `config.yaml` (or `.toml`) from `--data-dir` (default `./data`, `/config` in Docker) and applies `TELECINE_*` environment overrides.

| Env var | YAML key | Default | Description |
| --- | --- | --- | --- |
| `TELECINE_HOST` | `host` | `0.0.0.0` | HTTP bind address |
| `TELECINE_PORT` | `port` | `8080` | Primary HTTP port (UI + Radarr + `/sonarr` + `/prowlarr`) |
| `TELECINE_SONARR_PORT` | `sonarr_port` | `0` (disabled) | Optional dedicated Sonarr `/api/v3` port (e.g. `8989`) |
| `TELECINE_DATA_DIR` | `data_dir` | `./data` | Config and SQLite directory |
| `TELECINE_API_KEY` | `api_key` | *(auto-generated)* | API key for external `*arr` tools |
| `TELECINE_AUTH_METHOD` | `auth_method` | `forms` | `forms`, `external`, or `none` |
| `TELECINE_AUTH_USERNAME` | `auth_username` | *(unset)* | Web UI login username |
| `TELECINE_AUTH_PASSWORD` | *(env-only)* | *(unset)* | Plaintext password hashed in memory at startup (never written to disk) |
| `TELECINE_AUTH_PASSWORD_HASH` | `auth_password_hash` | *(unset)* | Stored PBKDF2-SHA256 hash |
| `TELECINE_TMDB_API_KEY` | `tmdb_api_key` | *(unset)* | Optional direct TMDB v3 key (movies default to `api.radarr.video/v1` when empty) |
| `TELECINE_SKYHOOK_BASE_URL` | `skyhook_base_url` | `https://skyhook.sonarr.tv/v1/tvdb` | TV metadata endpoint |

## API Endpoints

| Surface | URL on `:8080` | Dedicated port (optional) |
| --- | --- | --- |
| Web UI | `/` | — |
| Radarr v3 | `/api/v3/*`, `/radarr/api/v3/*` | — |
| Sonarr v3 | `/sonarr/api/v3/*` | `:8989/api/v3/*` (`TELECINE_SONARR_PORT=8989`) |
| Prowlarr v1 | `/prowlarr/api/v1/*` | — |
| Torznab Proxy | `/prowlarr/all/api`, `/prowlarr/{id}/api` | — |
| Health Probe | `/ping` | `:8989/ping` |

### Rotate an API key

Authenticate with the current key and send the replacement to the Radarr-compatible
host endpoint. Omit `apiKey` when editing other host settings, and save changes to
host passwords or client secrets in a separate request before rotating.

In a private directory, create `current-key.header` and `replacement-key.json` with
permissions `0600` before entering either key. Use a trusted editor (without backup
files) to put `X-Api-Key: <current key>` on a single line in the header file and
`{"apiKey":"<replacement key>"}` in the JSON file. Run curl from that directory:

```bash
curl --silent --show-error --output /dev/null --write-out '%{http_code}\n' \
  --request PUT 'http://localhost:8080/api/v3/config/host?rotateApiKey=true' \
  --header @current-key.header \
  --header 'Content-Type: application/json' \
  --data-binary @replacement-key.json
```

A `202` response means rotation succeeded. Remove both credential files afterward.

To deliberately restore a previously superseded key, use `allowSupersededApiKey=true`
instead. If `TELECINE_API_KEY` manages the key, change the environment variable and
restart Telecine instead. Live rotation requires a filesystem that supports
durable config directory sync.

## Migrating from Radarr, Sonarr, Prowlarr, or Bazarr

Upload backup `.zip` archives (or connect to a live instance) directly in the web UI at `/migration`, or run the CLI:

```bash
telecine import-radarr   --backup /path/to/radarr_backup.zip    --data-dir /config --dry-run
telecine import-sonarr   --from-db /path/to/sonarr_backup.zip   --data-dir /config --dry-run
telecine import-prowlarr --from-db /path/to/prowlarr_backup.zip --data-dir /config --dry-run
telecine import-bazarr   --backup /path/to/bazarr_backup.zip    --data-dir /config --dry-run
printf '%s\n' "$BAZARR_API_KEY" | telecine import-bazarr --url http://bazarr:6767 --api-key-stdin --data-dir /config --dry-run
```

Radarr and Sonarr imports check, against disk at the path the backup records, the files of every movie and series they import; the files of media they cannot import, such as media with no quality profile in the backup or in Telecine, are not checked. A preview (`--dry-run`) lists each file that is missing with its likely cause, and an import without `--dry-run` refuses to run while any of those files is missing, before it writes anything. If files are missing because a library is not mounted or Telecine sees it at another path, fix the mount or path and preview again. To import the rest and leave those files out, rerun with `--skip-missing-files`; the report lists what was skipped. Movies and episodes new to Telecine are imported without the skipped file, and a movie or episode already in Telecine keeps the file it has there. File rows already in Telecine are never removed by an import.

Re-running any import is idempotent and skips unsupported providers with an explicit summary. For Bazarr, live API imports migrate settings, providers, language profiles, and movie/series profile assignments; supply a backup `.zip` (or `--from-db bazarr.db`) to also migrate subtitle history and blocklist.

For `import-radarr --dry-run` or `import-sonarr --dry-run` against an existing Telecine database, allow enough space in the system temporary directory for a private database copy, including WAL data. On Unix, set `TMPDIR` to use another volume.

If the backup has no named quality profile, a Radarr or Sonarr import without `--dry-run` or `--skip-missing-files` first checks the Telecine database for a profile. When Telecine is stopped and its database has an uncheckpointed WAL but no `-shm` file, that check reads a private copy of the database and WAL, so allow space for it in the system temporary directory. On Unix, set `TMPDIR` to use another volume.

Sonarr live API imports are limited to 500 pages each for history and blocklist (200 entries per page). If either exceeds that limit, import a Sonarr backup ZIP or offline `sonarr.db` with `--from-db` instead.

## Development

Requirements: Go 1.27.4+, Node `^22.12.0 || >=24`, pnpm 12, `ffprobe` (for MediaInfo/importer tests), `golangci-lint`, `sqlc`.

```bash
make build-ui       # Build SvelteKit UI into internal/webui/dist
make build          # Build static bin/telecine
make test           # Run full race-enabled Go test suite
make lint           # Run golangci-lint
pnpm --dir web test # Run frontend unit tests
make test-ui-smoke  # Run headless Chrome UI smoke tests
docker buildx bake  # Build local multi-stage container image
```

To run the Vite dev server against a local Go backend, `pnpm --dir web dev` proxies `/api`, `/sonarr`, `/prowlarr`, and `/ping` to `http://127.0.0.1:8080` by default. Set `TELECINE_DEV_BACKEND` in your shell or `web/.env.local` to point the dev proxy at a backend on another host or port:

```bash
TELECINE_DEV_BACKEND=http://127.0.0.1:7878 pnpm --dir web dev
```

## License

Dual-licensed under either of:

- [MIT License](LICENSE-MIT)
- [Apache License, Version 2.0](LICENSE-APACHE)

at your option.
