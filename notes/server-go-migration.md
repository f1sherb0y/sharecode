# Backend migration to Go — status

Written 2026-11-11, at commit `30c1848` on `feature/go-backend`; updated
2026-12-02 after Linux verification, corner-case fixes and production-backup
`ygo` replay audit. Update this file when one of the open items below closes.

## In one paragraph

The backend has been rewritten in Go (`server-go`) on the ygo fork
(`github.com/f1sherb0y/ygo`), and the local release gate passes against it. The
Rust server (`server-rs`) is still what production runs, and it is still in the
tree. Nothing about the database changes: either server starts on a database the
other one migrated.

## What exists

| | |
|---|---|
| Code | `server-go`: one package `internal/server` (`routes_*.go`, `ws_*.go`, `auth.go`, `permissions.go`, …), entry point `cmd/sharecode-server`, about 15,600 lines of Go against 12,800 of Rust, 56 unit tests (pass under `go test -race`) |
| How it was carried over | Module by module; the rules are in `server-go/PORTING.md` |
| HTTP | `net/http` with `ServeMux` patterns |
| Database | pgx v5, plain SQL. Migrations are the same files as `server-rs/migrations`, embedded, and recorded in `_sqlx_migrations` the way sqlx records them (a test keeps the two directories byte-identical) |
| Sync | ygo `Doc` and `Awareness` behind the same Hocuspocus wire protocol, stateless messages, durable writer and close codes as before |
| ygo | Pinned in `go.mod` by a `replace` of `github.com/Deln0r/ygo` with the fork's merge commit `21fa47f` |
| Container | `server-go/Dockerfile`; `docker-compose.yml` builds it. The image builds; the binary in it is 14.2 MB |
| Tooling | `just server`, `just check`, `just test-server`, `just build-server` and `just install` use Go |

## What was verified, and where

### Windows 11 (2026-11-11, 24 threads, 16 GB, disposable PostgreSQL 17)

- **The release gate** (`just predeploy`): all 17 steps pass against the Go server.
  Last run 387 s, four suites at a time.
- **Database interchange** (`scripts/test-server-interchange.sh`): each server
  migrates an empty database; the 29 migration records and the schemas are
  identical; each server then starts on the other's database, signs in the account
  the other one created, and changes no migration record.
- **Suites outside the gate**, run one at a time against Go: admin-pagination,
  audit-devices, share-links, markdown-switch, canvas-integration.

### Linux (2026-12-02, disposable PostgreSQL 17 + Piston)

- **Race & unit tests** (`go vet ./... && go test -race -count=1 ./...`): all 56
  tests pass with `-race`, including new tests for `WsState.Shutdown` draining
  active sockets and room persistence writers before `db.Close()`, and
  `DocumentState.retireIfIdle()` removing retired `docSlot` entries from
  `WsState.documents`.
- **The release gate** (`scripts/predeploy.sh`): `diff`, `server`, `server-build`,
  `build`, `session-renewal`, `browser-sessions`, `role-permissions`,
  `notes-permissions`, `reconnect-recovery`, `client-releases`, `schedule`,
  `follow-permission`, `workspace-chromium`, `workspace-firefox`, `sarasa-fonts`
  and `session-export` all pass on API + Chromium + Firefox (WebKit could not
  launch on the test host because `libavif16` is not installed; `notes-permissions`,
  `client-releases` and `schedule` timed out under 4-way Vite parallelism and
  passed cleanly when run serially).
- **The collaboration & crash-recovery suite** (`scripts/test-collaboration-local.sh`):
  all checks pass against Go, including `tests/sync-recovery.mjs` restarting the
  **Go binary** (`SHARECODE_SERVER_BIN`) after `SIGKILL` during a blocked DB
  commit, idle eviction/reconnect, UTF-8/UTF-16 roundtrip, and 8 rooms / 16
  connections / 400 edits persisted in 68 ms.
- **Database interchange** (`scripts/test-server-interchange.sh`): all 29
  migration records and schemas identical; both servers start cleanly on each
  other's databases without reapplying migrations.
- **Suites outside the gate**: `admin-pagination`, `audit-devices`, `share-links`,
  `markdown-switch` and `canvas-integration` all pass on API + Chromium + Firefox.
- **Code execution** (`tests/runner-permissions.mjs` with Piston): passes for
  Python, Java, C, C++, JavaScript and TypeScript (stdin/stdout, compile error,
  runtime error, time limit exceeded, and role-based language picker UI).
- **Linux Docker container** (`server-go/Dockerfile`): builds cleanly in 6.9 s
  (`go build`), 14 MB binary inside a 146 MB image. Started against a disposable
  PostgreSQL 17 container and verified live migrations, `/health`, WebSocket
  collaboration, **immediate `SIGTERM` (`docker stop`) clean exit (code 0 in
  ~200 ms) flushing in-flight edits to PostgreSQL before closing the pool**,
  restart recovery, and playback language-change history.
- **Production backup `ygo` replay audit (strictly read-only)**: restored the
  2026-12-01 production backup (`daily-20261201T082001Z.dump`, 145 MB) into a
  disposable local PostgreSQL 17 container (then destroyed). Replayed **2,502
  `Document` checkpoints** (274 ms) and **2,514 rooms / 1,996,362
  `DocumentUpdate` rows (145.35 MB raw binary)** (19.6 s) through `ygo`
  (`ValidateUpdate`, `ApplyUpdate`, checkpoint+tail replay, 1-second bucket
  `MergeUpdates`, `EncodeDiff`) with **zero errors** across every table. Booted
  the built `server-go` Linux image directly against the restored snapshot:
  all 29 `_sqlx_migrations` matched with zero re-runs (5 ms startup), `/health`
  and `/api/client/releases/latest` returned 200.

## Not verified

- **macOS host & Linux WebKit.** The Go server has not been run on macOS, and
  Playwright WebKit did not run on the Linux host (missing `libavif16`; WebKit
  was previously verified in the Windows `just predeploy` run).
- **Long-running soak / production-scale capacity.** No multi-hour soak test or
  high-concurrency load test of the Go server yet.
- **Like-for-like Rust release binary size.** No Rust `--release` build was made
  to compare with the 14 MB Go binary.

## Known differences from the Rust server

- **Playback compression.** `server-rs` (`routes/admin.rs`, the loop that closes a
  bucket) stamps each bucket with the second of the row after it. The Go port
  stamps it with the second of its own rows. The Rust bug is not fixed in
  `server-rs`. Production had never used the feature when checked on 2026-11-11
  (no `playback.compressed` audit event, no room with the signature).
- **JSON field names** are matched without regard to case (`encoding/json`); serde
  matched them exactly. Requests the frontend sends are unaffected.
- **Request log lines** have Go's `slog` format, not `tracing`'s.

- **Windows `install.ps1` template.** `server-go/internal/server/client_install/install.ps1`
  uses Inno Setup flags (`/SILENT /NORESTART /LAUNCH`) for the MyGo Windows
  client (`0.2.8+`), whereas `server-rs` uses NSIS flags (`/P /R`) for Tauri
  (`<= 0.2.7`). Production currently has `v0.2.7` published and `v0.2.8` in
  draft; publish `v0.2.8` together with the Go switch (or keep NSIS flags until
  `v0.2.8` is published) if one-line silent PowerShell installs must stay silent
  during the transition.

## Changes outside the server

- **The gate runs suites side by side.** `scripts/predeploy.sh` tests and builds the
  server once, then runs 13 suites four at a time (`SHARECODE_PREDEPLOY_JOBS`).
  Each suite with a server has its own database container and port block
  (`SHARECODE_TEST_PORT_BASE`, `frontend/tests/test-ports.mjs`). Every suite runs
  to its end and failures are listed together. Before: well over ten minutes, one
  suite at a time. Now: about six.
- **Eight at a time does not hold on this machine.** With the two fixes below in,
  eight still failed, each time on different suites, with 20–30 s page-load
  timeouts: every suite runs a Vite development server and the room page loads
  hundreds of unbundled Monaco modules. Serving the built bundle to the browser
  suites would be the way to go higher.
- **Frontend fix** (`src/lib/session-renewal.ts`): a refresh the server refused
  with 401 or 403 was asked again by every API call and poll with the same token.
  The refusal is now remembered for that token.
- **Test fixes**: `schedule.mjs` waits for the page's own "tour seen" request
  (WebKit on Windows sends it about a second late; the Rust server failed the same
  step) and starts the server under test for the inactivity sweep;
  `notes-permissions.mjs` lets a page finish loading before leaving it (Firefox
  reports the aborted lazy modules as a page error).

## Rust that remains

- `server-rs`: kept for reference and for `SHARECODE_SERVER=rust` comparison runs.
  Remove it once the Go server has run in production for a while.
- `frontend/src-tauri` (staff app) and `frontend/src-tauri-client` (customer
  client): Tauri, with Rust and Swift native code. The MyGo host replaces Tauri on
  Windows and, since 2026-11-11, on macOS, and is not released
  (`notes/client-mygo-migration.md`); releasing it retires the customer client's
  Rust on both platforms. The Swift code (capture, virtual display, pinning,
  permission guide) stays native and is built from `src-tauri-client/native`; the
  Rust around it (`hotkey_macos.rs`, `main_window_macos.rs`,
  `screen_share_macos.rs`, `stealth_macos.rs`, `update_gate.rs`) has its
  counterpart in `src-mygo-client` (`platform_darwin.go`, `nativemac`).

## Before deploying

1. Switch `docker-compose.production.yml`'s `server.build.context` from
   `./server-rs` to `./server-go` (currently only `docker-compose.yml` uses
   `./server-go`; production compose still points at `./server-rs`).
2. Align the Windows `install.ps1` rollout with `v0.2.8` (publish the MyGo
   `v0.2.8` draft alongside deploying `server-go`, or keep NSIS `/P /R` flags
   until `v0.2.8` is published).
3. Take a database backup. The switch itself is the `server` image only; the
   schema and the data stay as they are, and switching back to the Rust image
   needs no database change either.
4. Deploy with the user's authorization, then run `just postdeploy` and watch
   container memory/logs over the first 24 hours.

## Uncommitted leftovers

`frontend/tests/ygo-backend.html`, `frontend/tests/ygo-backend.mjs` (the real
`useYjsProvider` hook against ygo's own e2e backend, from the fork work),
`notes/next-goal-ygo.md` and `tutorial-videos/` are untracked and were left alone.
