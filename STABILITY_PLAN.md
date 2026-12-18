# Stability plan

Baseline: `origin/main` at `1ef50e2`. Local `main` is three merges behind and must be synced before any work starts.

## Goal

Telecine never loses a media file and never removes a download it has not provably imported, including across a crash or restart at any point. Everything in this plan serves that sentence. Work that does not serve it is listed under "Deferred" and stays out.

Supported platforms are Linux and macOS. Nothing else.

## Why the current approach does not converge

The download → import → cleanup lifecycle has no single source of truth, so each review round finds a new stale-belief bug and each fix adds another marker, receipt or lock.

Authority over "is this imported, may I delete that" lives in four stores:

| What | Where today |
|---|---|
| Movie download completion | JSON markers in `metadata_cache` (`movie:download_import_complete:*`, `movie:download_import_pending:*`), `internal/scheduler/download_completion.go` |
| TV download completion | `episode_import_attempts` and `episode_import_commits` tables, `internal/importer/episode_import_attempt.go`, `episode_download_completion.go` |
| Pending file cleanup | JSON list in the `settings` table keyed per movie or series, `internal/importer/pending_cleanup.go` |
| The queue | In-memory map, `internal/scheduler/tracked.go`, rebuilt by polling |

On top of that, 14 call sites in `internal/scheduler` infer state from `history` rows, and a "generation" is a client timestamp whose meaning differs per download client kind.

File mutation is spread across five packages. Outside `internal/importer`, raw `os.Rename` / `os.Remove` / `os.RemoveAll` calls sit in `scheduler/service.go`, `scheduler/tv_service.go` (about 17 sites, including a hand-written stage/backup/publish sequence for sidecars), `api/v3/movies.go`, `api/v3/movie_move_cleanup.go`, `library/service.go`, `library/series_service.go` and `subtitle/scanner.go`. Each has its own crash handling.

Recovery is opportunistic. Startup only deletes stale temp files (`cmd/telecine/main.go:474`). Unfinished cleanup replays only from call sites inside the import functions for the same movie or series.

The measurable symptom: between PR #5 and PR #16, `tv_service.go` grew from 2,647 to 5,033 lines, `episode_importer.go` from 1,217 to 2,625, `api/v3/movies.go` from 2,279 to 3,461. PR #14 still received 63 findings. About 19,000 lines of tests are named after review rounds (`kritika_regression_test.go`, `pr6_r7_…`, `pr6_r10_…`, `*_fixes_test.go`).

## Target design

### Invariants

These are the definition of "stable". Every phase gate refers to them, and they are implemented as one executable checker (Phase 2).

- **I1 Catalog matches disk.** Every `movie_files` / `episode_files` row points at a file that exists with the recorded identity, or an open file operation explains the difference.
- **I2 No destructive step without a verified keeper.** A source file or a replaced library file is deleted only after the file that supersedes it exists at its final path with a verified identity, and the file and its directory entry are synced.
- **I3 No client removal without proof.** A download is removed from its client only when its job is in `removal_authorised` for the same generation the client reports now. That state is reachable only from `imported`, and `imported` only when every planned source has a committed file.
- **I4 Recovery is complete.** After startup recovery there are no open file operations and no unowned temp, backup or hold files under any library or download root.
- **I5 Recovery is idempotent.** Running recovery twice changes nothing the second time.
- **I6 Ambiguity is never destructive.** Unknown generation, unverifiable identity or legacy state always resolves to "keep the file, keep the download, tell the user".

### `download_jobs` table

One row per download, for movies and TV alike. It replaces the `metadata_cache` markers, both `episode_import_*` tables, history inference and the authority of the in-memory map.

```sql
CREATE TABLE download_jobs (
    id            INTEGER PRIMARY KEY,
    client_id     INTEGER NOT NULL,
    download_id   TEXT    NOT NULL,            -- normalised: trimmed, upper-case
    generation    TEXT    NOT NULL,            -- client item identity; '' = unknown
    origin        TEXT    NOT NULL CHECK (origin IN ('grab','external','manual')),
    media_type    TEXT    NOT NULL CHECK (media_type IN ('movie','series')),
    movie_id      INTEGER,
    series_id     INTEGER,
    episode_ids   TEXT    NOT NULL DEFAULT '[]',
    release_title TEXT    NOT NULL DEFAULT '',
    state         TEXT    NOT NULL,
    plan_json     TEXT    NOT NULL DEFAULT '{}', -- source inventory + identities + targets
    message       TEXT    NOT NULL DEFAULT '',
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL,
    imported_at   TEXT,
    removed_at    TEXT,
    UNIQUE (client_id, download_id, generation)
);
```

States and legal transitions:

```
grabbed → downloading → completed → importing → imported → removal_authorised → removed
                 │            │           │
                 └────────────┴───────────┴──→ import_blocked ⇄ importing
any non-terminal → failed | ignored
```

Rules:

- A transition is one function in `internal/domain/state_machines.go` (which already holds `TrackedDownloadState`) and one `WithDurableTx`. No other code writes `state`.
- A job with `generation = ''` can reach `imported` but never `removal_authorised` (I6).
- The API-facing `TrackedDownloadState` values (`queued`, `import_pending`, …) are derived from `state`; the wire format does not change.
- Live progress (bytes left, ETA, client status text) stays in memory as an overlay keyed by job id. It is display data, not authority. Losing it on restart is harmless.
- `history` becomes a write-only log. Nothing reads it to decide anything.

### `file_ops` table and `internal/fsjournal`

`fsjournal` is the only package allowed to create, rename, link, copy or remove anything under a library root, a download root or the recycle bin.

```sql
CREATE TABLE file_ops (
    id           INTEGER PRIMARY KEY,
    group_id     TEXT    NOT NULL,             -- one import / move / rename = one group
    seq          INTEGER NOT NULL,
    job_id       INTEGER REFERENCES download_jobs(id) ON DELETE SET NULL,
    media_type   TEXT    NOT NULL,
    media_id     INTEGER NOT NULL,
    kind         TEXT    NOT NULL CHECK (kind IN
                   ('place','retire','remove_source','rename','move_dir','remove')),
    src          TEXT    NOT NULL DEFAULT '',
    dst          TEXT    NOT NULL DEFAULT '',
    hold_path    TEXT    NOT NULL DEFAULT '',
    src_identity TEXT    NOT NULL DEFAULT '{}',
    dst_identity TEXT    NOT NULL DEFAULT '{}',
    status       TEXT    NOT NULL CHECK (status IN ('intent','applied','done','aborted')),
    created_at   TEXT    NOT NULL,
    finished_at  TEXT,
    UNIQUE (group_id, seq)
);
```

Protocol for every group:

1. **Intend.** One durable transaction inserts all ops with status `intent`, non-destructive ops first, destructive ops (`retire`, `remove_source`, `remove`) last.
2. **Apply non-destructive ops.** Each step is idempotent and checkable from disk by identity. Copies go to a temp name, are synced, then published with a no-replace rename (`renameat2(RENAME_NOREPLACE)` on Linux, `renamex_np(RENAME_EXCL)` on macOS), then the directory is synced.
3. **Commit.** One durable transaction marks those ops `applied`, writes the catalog rows (`movie_files`, `episode_files`), and performs the job transition. This is the single commit point.
4. **Apply destructive ops.** Only now, each re-verifying the keeper's identity first (I2). Mark `done`.

Recovery, run at startup before the scheduler starts and before any new group on the same media:

- Group never committed (step 3 did not happen): undo published non-destructive ops whose destination identity matches what we wrote, mark `aborted`. Sources are untouched by construction.
- Group committed: roll destructive ops forward, each still gated on the keeper check. If the check fails, leave the file, mark the op `aborted`, raise a health message (I6).

The existing logic in `transfer.go` (`copyAtomic`, `syncDir`, backup naming), `pending_cleanup.go` (`fileIdentity`, `verifyRetainedCopy`, source holds) and `sidecar_rename_{linux,darwin}.go` moves into `fsjournal`. It is relocated and put behind the protocol, not rewritten.

`fsjournal` takes an `FS` interface for its syscalls. Production uses the real one; the crash harness uses a faulting one. `TransferHooks` in `transfer.go` is the existing seed for this and is replaced by it.

Concurrency model stays as it is: one serving process per database (`lockServingDatabase`) and per-movie and per-series in-process locks. The one lock table is `fsjournal.LockMedia`; callers take the lock and pass it, already held, to `Journal.Begin`.

### Scheduler shape after the change

One poll loop and one completion handler operate on `download_jobs`. Movie and TV differ behind a small adapter:

```go
type mediaAdapter interface {
    Match(item download.DownloadItem, history grabInfo) (target, error) // which movie / episodes
    Plan(ctx context.Context, job Job) (importPlan, error)               // sources → destinations
    Commit(q *sqlc.Queries, job Job, placed []placedFile) error          // catalog rows, inside the journal's commit tx
    Notify(ctx context.Context, job Job)
}
```

This is deliberately not a generic "pipeline of steps". The loop is ordinary code; only the four media-specific decisions are behind the interface.

## Phases

Each phase is one or more PRs against an integration branch `architecture/stability` (CI already triggers on `architecture/**`). Every PR must be green on both Linux and macOS before merge. Aim for PRs under roughly 1,500 changed lines, excluding pure deletions.

### Phase 0: Baseline and rules

- Sync local `main` to `origin/main`. Create `architecture/stability`.
- Require the "Go build, test & lint" check for merge on `main` and `architecture/**`. PR #14 merged with it failing; that must not be possible.
- Freeze: Kritika findings about lifecycle or file safety are no longer patched individually. Each is recorded against the invariant it violates and closed by the phase that makes it impossible.

Gate: branch protection is on; `go test -race ./...` and lint pass on the baseline.

### Phase 1: Platform cut

- Delete Windows, BSD and OpenBSD files: 13 `_windows`, `diskspace_bsd.go`, `diskspace_openbsd.go`, `fs_mount_bsd.go`, and the Windows-only tests in `prowlarrimport`, `sonarrimport`, `radarrimport/sqlitesnap`, `scheduler`.
- Remove each `_other.go` fallback where Linux and macOS are both covered by `_unix`, `_linux` or `_darwin` files (11 candidates). Merge `_unix` + `_other` pairs into one untagged file where the `_unix` body is the only real implementation.
- Remove `runtime.GOOS` branches for unsupported systems in the 6 non-test files that have them (`api/*/system.go`, `config/config.go`, `importer/pending_cleanup.go`, `importer/transfer.go`, `sqlitesnap/vfs_live_ro.go`) and in tests.
- Add a `macos-latest` job to `ci.yml` running `go build` and `go test -race ./...`. Keep the Darwin release targets.
- State the support matrix in the README.

Gate: `GOOS=linux` and `GOOS=darwin` build and test green in CI; `GOOS=windows go build ./...` fails at compile time rather than building a half-working binary.

### Phase 2: Invariant checker and crash harness

- `internal/invariants`: a pure checker that takes a store and the configured roots and returns violations of I1–I5. Expose it as `telecine doctor` (read-only).
- `internal/crashtest`: a harness that sets up a temp library and download directory plus a fake download client, runs one scenario, aborts at a chosen step, reopens the store, runs startup, and calls the checker. It enumerates every abort point rather than sampling.
- Scenarios, each for movie and TV: first import (hardlink, copy, cross-device move), upgrade replacing an existing file, season pack, import with sidecars, library rename, root-folder move, delete with recycle bin, download-ID reuse with a new generation, client removal after import.
- In this phase the abort points are the seams that exist today (`TransferHooks`, a transaction hook in `store`). Coverage widens automatically in Phase 3 when `fsjournal.FS` becomes the seam.
- A small second tier runs the real binary in a subprocess and sends `SIGKILL`, to prove the in-process harness is honest.

Gate: the harness runs in CI. Scenarios failing on today's code are recorded in a checked-in expected-failures list with the violated invariant. That list is the backlog for Phases 3–5 and must only shrink.

Known limit: this models process death, not power loss with unsynced data. Phase 3 adds a faulting `FS` that drops unsynced directory entries on "crash" to cover that.

### Phase 3: `fsjournal`

- Migration `010_file_ops.sql`.
- Package `internal/fsjournal` with the `FS` interface, identities, the four-step protocol, group locking and recovery.
- Startup calls `fsjournal.Recover` before `sched.Start` in `cmd/telecine/main.go`, replacing `CleanupStartupTempFiles`.
- Unit tests plus the crash harness run against `fsjournal` directly with the faulting `FS`, including the unsynced-entry model.

Gate: for every abort point in every `fsjournal` scenario, I1, I2, I4 and I5 hold. No production caller uses it yet.

### Phase 4: Move every caller onto the journal

One PR per step, in this order, each deleting the code it replaces:

1. Movie import (`importer.ImportDownload`, `RescanMovie`).
2. TV import (`importer.ImportEpisodeDownload`, episode rescan, sidecar promotion).
3. Scheduler renames and the sidecar stage/backup sequence (`service.go` ~2185–2265, `tv_service.go` ~1051–1136 and ~3512–3782).
4. API movie moves and deletes (`api/v3/movies.go`, `movie_move_cleanup.go`). The file logic moves to `internal/library`; handlers keep only request parsing and response writing.
5. Library deletes (`library/service.go:949`, `series_service.go:1453,1541`).
6. Subtitle writes (`subtitle/scanner.go`).

Then:

- Startup, not a SQL migration, converts the pending-cleanup entries in `settings`: before the scheduler starts it verifies each list against disk, adopts a proven list into `file_ops` as one committed group and deletes its key in the same transaction, and keeps a list it cannot prove in `settings`, reported, where it keeps blocking that media's downloads and file changes until the user resolves it. `pending_cleanup.go` is deleted; the old format is still read by the startup conversion (`internal/importer/legacy_cleanup.go`), by the checks for a kept list (`internal/importer/legacy_cleanup_record.go`), and by the invariants checker (`internal/invariants/operations.go`).
- Add a `forbidigo` rule to `.golangci.yml` rejecting `os.Rename`, `os.Remove`, `os.RemoveAll`, `os.Link`, `os.Symlink` outside `internal/fsjournal`, with an explicit allowlist for packages that only touch their own temp files (`radarrimport`, `sonarrimport`, `bazarrimport`, `prowlarrimport`, `api/v3/migration.go`, `config`).

Gate: lint rule on and passing; expected-failures list contains no I1, I2, I4 or I5 entries; `*.telecine.tmp`, backup and `.telecine-source-*` handling exists only in `fsjournal`.

### Phase 5: `download_jobs`

- Migration `012_download_jobs.sql` and transitions in `domain/state_machines.go` with a table-driven test of every legal and illegal transition.
- Cut movies over: polling creates and advances jobs; `download_completion.go` markers and `markMovieDownloadImportPending` are deleted.
- Cut TV over: `episode_import_attempts` / `episode_import_commits` and their importer code are deleted; the plan lives in `plan_json`, committed sources are `file_ops` rows.
- The queue endpoints read `download_jobs` joined with the in-memory progress overlay. `trackedDownloadStore` shrinks to that overlay.
- Remove all 14 history-inference call sites.
- Data migration `013`: a completed `episode_import_attempts` row becomes a job in `imported` with its generation; everything else (movie markers, incomplete attempts, history-only knowledge) becomes `imported` with `generation = ''`, which can never be auto-removed (I6). Then drop the old tables and marker keys.

No dual-write period. Each cutover PR switches reads and writes together and deletes the old store, so there is never a moment with two authorities.

Gate: expected-failures list is empty; I3 holds at every abort point of the "client removal" and "download-ID reuse" scenarios; a restart mid-download shows the same queue as before the restart (minus live progress).

### Phase 6: Merge the scheduler halves

- Introduce `mediaAdapter` with a movie and a TV implementation.
- Replace the paired poll, completion, failure-handling and removal functions in `service.go` and `tv_service.go` with one implementation each.
- Split what remains by responsibility into files of a readable size (polling, grabbing, search/RSS, maintenance).

Gate: no poll, completion, failure or removal function exists in both a movie and a TV variant; crash harness unchanged and green; behaviour tests unchanged and green.

Amendments (approved 2026-12-15):

- **The adapter's methods replace the sketch above.** Since Phases 4 and 5 the importer builds the plan and commits the job `imported` inside the journal's commit, so `Plan` and `Commit` are one call into the importer. What still differs per media is where an item belongs, whether a completed job may import, the import call, the removal proof and how a failure is recorded. The interface is `target`, `importable`, `importDownload`, `settle`, `proveRemoval`, `importUnfinished`, `recordFailure`, `failed`, `retry` and `redownload`, plus accessors. It is still one interface, not a pipeline of steps.
- **"Crash harness unchanged" means:** the same scenarios and checks, and `expected_failures.txt` unchanged. Abort sites are named after the function that commits, so a rename renames them. Each PR therefore lists every scenario's abort sites with `-sites`; no scenario may lose one, and every renamed site maps one to one.

### Phase 7: Test consolidation

- For each review-round test file (`kritika_regression_test.go`, `pr6_*`, `*_fixes_test.go`): keep tests that assert behaviour through a public entry point and move them next to the feature under a name that says what they assert; delete tests that assert internals which no longer exist, noting which invariant or harness scenario covers the case.
- Do this per package as Phases 4–6 touch it, not as a single late sweep. Phase 7 is the cleanup of whatever is left.

Gate: no test file is named after a PR or a review tool.

### Phase 8: Soak

- Run the existing QA sandbox (`qa/`) end to end with `telecine doctor` after every journey.
- Run against a real library for one week with automatic client removal off and `doctor` nightly. Then one week with removal on.
- Any violation found here becomes a harness scenario first, then a fix.

Gate: two weeks, zero invariant violations, zero manual repairs. Merge `architecture/stability` to `main` and tag a release.

## How to use Kritika during this work

- Run it on every phase PR as now.
- Triage each finding into one of three: (a) invariant violation → add a harness scenario that fails, then fix; (b) real bug outside the lifecycle → fix normally; (c) belongs to a later phase → note and move on.
- Never add state (a new marker, receipt, hold or lock) in response to a finding. If a finding seems to need one, the journal or the job state machine is missing a case; fix it there.

## Deferred

Not part of this plan, because none of it affects whether a file or download survives:

- Merging the four backup importers (`radarrimport`, `sonarrimport`, `bazarrimport`, `prowlarrimport`) into a shared reader.
- Centralising API response types across `api/v3`, `api/sonarr`, `api/prowlarr`.
- Decoupling Go tests from the web build in CI.
- `decisions.tsv`, `.pi/`, the `go` directive in `go.mod`.

## Risks

- **Phase 5 migrates live state.** Mitigated by I6: the worst outcome of a wrong conversion is a download left in the client.
- **Phase 4 is the largest behavioural change.** Mitigated by ordering (movie import first, the simplest path) and by the harness gating each step.
- **Parity tests may pin current quirks.** Fixture-parity tests against real Radarr/Sonarr behaviour stay authoritative for API shape and decisions. Where one pins a file-handling quirk that contradicts an invariant, the invariant wins and the test changes.
- **macOS and Linux differ on rename and sync semantics.** Mitigated by the Phase 1 macOS CI job and by keeping both syscall paths behind `fsjournal.FS`.
- **The integration branch drifts from `main`.** Mitigated by freezing lifecycle changes on `main` (Phase 0) and rebasing weekly.
