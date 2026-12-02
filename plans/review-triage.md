# Review-fix triage: fork-owned vs upstream-drift vs backlog

Input: themed project-wide review (verdict `request_changes`). Boundary verified
against `upstream/main`: 23 files fork-added, 62 fork-modified, 8 upstream
workflows deliberately deleted (incl. `go-ci-windows.yml` by fork commit
`a08fe31 "ci: Remove Windows CI"`).

## Category 1 — Fork-specific code: do freely, zero drift

These touch files the fork added or owns end-to-end. No rebase friction, no
upstream considerations.

| # | Fix | Files | Effort |
|---|-----|-------|--------|
| 1.1 | **BLOCKER**: wrap the four load-lock functions in `apiUrl()` (`engageGlobalLock`/`releaseGlobalLock`/`lockModel`/`unlockModel` use raw `fetch("/api/...")`) + one test per function asserting URL/method/error propagation | `ui/src/stores/api.ts:529-552`, `ui/src/stores/api.test.ts` | ~4 lines + 4 tests |
| 1.2 | `performance.every` ignored on reload: `ProcessStats.UpdateConfig` changes `p.every` but the running ticker keeps its creation-time interval. Stop→Start when the interval changes; also capture the interval under the lock before spawning the `Start()` goroutine (kills the unsynchronized read) | `internal/perf/gpu_procs.go` (fork file) | small |
| 1.3 | `containerNameResolver.nameFor` runs two docker CLI calls (~10s) while holding the resolver mutex, stalling `/api/performance`. Double-checked locking: check TTL outside the lock, re-lock + re-check before re-fetching | `internal/server/container_name.go` (fork file) | small |
| 1.4 | Adoption plan→attach window: container dying between plan and attach leaves the model stuck until manual `docker rm`/`docker start` + reload. Re-arm adoption on attach failure (fall back to fresh start / re-plan) | `internal/server/adoption.go` (fork file) + test for the window | medium |
| 1.5 | `modelProcessVramMB` exists twice in `gpu_vram.go` (cached method in prod, uncached free function used only by a test) with divergent behavior. Delete the free function, point its test at the method | `internal/server/gpu_vram.go`, `gpu_vram_test.go` (fork files) | trivial |
| 1.6 | `recordInflightCounts` never records a zero point for models that vanish via event drop (cosmetic sparkline artifact) | `ui/src/stores/inflightActivity.ts` + test (fork files) | trivial |
| 1.7 | `ring.Buffer.Len()` was added by the fork and is never called (`Cap()`/`Latest()` are used). Remove | `internal/ring/buffer.go` | trivial |
| 1.8 | **Decision + action**: Windows-specific Go (~1.1K lines, mostly upstream's PDH/D3DKMT/hw/process code) ships with zero automated coverage after `a08fe31` deleted `go-ci-windows.yml`. Recommended end-state: add a `windows-latest` job running `make test-windows` to the **fork-owned** `.github/workflows/test.yml`. This restores upstream parity (zero drift), keeps the `Makefile:test-windows` target meaningful, and makes the `go-ci.yml:88` comment true again **without editing the upstream file**. Alternative end-state (if the removal was deliberate): drop the platform split entirely — remove the `test-windows` target, the Windows build targets, and fix the two comments | `.github/workflows/test.yml` (+ Makefile) | small |

## Category 2 — Isolated changes on shared/upstream-derived code: minimal drift

Small, self-contained changes to files that are (currently) unchanged from
upstream. Each is also an upstream PR candidate — filing the PRs converts the
fixes to zero drift once upstream merges and our next `make sync-upstream`
picks them up.

### This round (the report's blocking security set)

| # | Fix | Files | Drift cost |
|---|-----|-------|------------|
| 2.1 | **BLOCKER (security)**: stored XSS — set `allowDangerousHtml: false` on `remarkRehype` (and the stringify flag) so raw HTML in model markdown is stripped instead of passed through to `{@html}`. No new dependency. Katex/Highlight are unaffected (they generate hast nodes, not raw HTML from source) — verify with an HTML-laden markdown fixture on Playground + Help agent | `ui/src/lib/markdown.ts:145-148` (unchanged upstream file, two tokens) | minimal |
| 2.2 | **BLOCKER (security, companion)**: `Content-Security-Policy` header on UI responses, set in `handleUI` before serving | `internal/server/ui.go` (unchanged upstream file, one function, ~5 lines) | minimal |
| 2.3 | **Fold into 2.1's commit**: constant-time API-key comparison (`crypto/subtle.ConstantTimeCompare`) | `internal/server/auth.go:28` (unchanged upstream file, one line) | minimal |

### Cheap follow-ups (non-blocking)

| # | Fix | Files | Notes |
|---|-----|-------|-------|
| 2.4 | Build `simple-responder` inside `make test-dev` (a ~1s build) so the 30 process-lifecycle tests that silently skip on a fresh checkout actually run; upstream's `test-dev` line is identical, so PR upstream | `Makefile` | kills "the real-process suite can be invisible" |
| 2.5 | Pin a Go 1.27-compatible `staticcheck` and distinguish "toolchain failed" from "no findings" (currently `staticcheck ./... \|\| true` masks a version-mismatch no-op) | `Makefile:51` | same line upstream; PR upstream |
| 2.6 | Latent data race on `Monitor.level`/`prefix`/`timeFormat`, reachable in production on every config reload while proxy handlers log | `internal/logmon/logging.go` (~10 lines, upstream file) | file upstream issue + PR; fix locally meanwhile |
| 2.7 | Document `internal/event` provenance (vendored port of kelindar/event, MIT) as a package doc comment; keep the port | `internal/event/event.go` (fork already modified this file's `Del`) | one comment; PR upstream |
| 2.8 | `perf.Controller.History()` copies the whole hour-long ring on every 5s UI poll (`?after=` makes the response incremental but not the copy). Serve the tail only | `internal/perf/controller.go` (upstream) + caller in fork-modified `internal/server/perf.go` | isolated one-method change; upstream PR |
| 2.9 | Document why the Docs Agent system prompt is canonically sourced from UI TypeScript with a `go generate` copy | `ui/src/lib/prompts/docsAgent.ts` + Go-side directive | comments only, optional |

## Category 3 — Everything else: backlog, decisions, upstream coordination, deliberate skips

### Structural refactor backlog (subsequent PRs, not this round)
- **`internal/server` god package** (Arch H1): ~19.5K lines, 65 methods on `*Server`. Extract along existing seams: API group, Tailcat surface, metrics/capture recording.
- **`main()`-owned two-generation lifecycle** (Arch H2): `reload()` in `llama-swap.go` implements the full hot-reload protocol incl. `DetachAdoptions`/`ShutdownWithDetach`. Introduce a `server.App`/supervisor owning `activeSrv`/`activeStore`. Design *with adoption in mind* — the fork's adoption feature is what entangled `main()` with the lifecycle; this refactor is where fork semantics should be formalized.
- **`config` is not a leaf** (Arch H3): move the MCP provider's jq engine out of `config/mcpprovider.go` to `mcptools`/`docagent`, move `peerModels` runtime state (which smuggles a copy of `cfg`) into the peer router, move docker-cmd validation out.
- **Adoption has no single home** (Arch M2): one config key with semantics across five packages + `main()`. Consolidate (e.g. `internal/adopt`) *after* fix 1.4 lands.
- **Four overlapping hardcoded route tables** (Arch M3): cheap first step is a pure-addition consistency test (new file, zero drift), then unify.

### Design decisions needed before code
- **`responseBodyCopier` unbounded buffering** (raised independently by Bugs + Performance themes): decide semantics first — truncate the capture past a cap, or skip capture entirely? Affects metering-path behavior on `/v1/images/generations`, `/sdapi/v1/txt2img`, `/v1/audio/speech`.
- **Synchronous post-response bookkeeping** (Performance M1): bounded async worker pool for usage-extract → INSERT/Prune (single serialized pure-Go SQLite conn + shared zstd encoder). Changes latency/ordering guarantees of the metering path; design first.
- **`handleShutdown` can block past its timeout** — completeness note only (bounded by SIGKILL escalation + main's force-exit backstop). Document, no code change.
- **`X-Forwarded-For` trusted without trusted-proxy validation** — documented design choice (`xff:` prefix, no auth impact). Keep.
- **Open-deployment resource exposure** (CORS defaults to `*`, no body-size cap on non-model `/api/*` POSTs, unbounded concurrent SSE streams) — decide: document in security notes, or set conservative defaults. Low priority.

### Test-coverage expansion (pure additions → zero drift, real effort → tracked issue)
- UI component smoke tests for the highest-risk routes: Playground streaming, Help agent, Activity filters, Models transitions. 186 Svelte components, 0 component tests; all 538 vitest cases target pure logic. Runs under the existing `ui-tests.yml` workflow — no CI changes needed.
- Go suite hygiene: `t.Parallel()` (~2 min serial suite), make `-short` meaningful or drop the flag, replace fixed sleeps, run the existing benchmarks in CI, test the `simple-responder` fixture itself.
- Root `main()` orchestration effectively untested incl. the new shutdown/adoption-detach semantics (cross-ref Arch H2) — address alongside the supervisor refactor.

### Upstream issues/PRs to file (goodwill + converts local fixes to zero drift)
XSS + CSP (2.1/2.2), constant-time auth (2.3), logmon race (2.6), event provenance (2.7),
`test-dev` fixture build (2.4), `staticcheck` pin (2.5), `History()` tail copy (2.8),
`internal/watcher` declaring `package configwatcher` (cosmetic — upstream issue only).

### Deliberate skips (cost > value)
- Rename the `internal/watcher` package (cosmetic upstream-origin mismatch; churn across imports).
- `internal/mcpserver` in-package tests (already covered cross-package).
- Perf micro-optimizations on bounded paths: `activity.Stats()` two scans (bounded at 1000 rows), event-dispatcher backpressure at defaults, per-line log broadcast allocation, `Docs.Search` lowercase recompute.

## Execution order for this round
1. Security commit: 2.1 + 2.2 + 2.3 (+ file the upstream PR).
2. `apiUrl()` lock fix + 4 tests (1.1).
3. Windows CI resolution (1.8) — recommend restore-in-`test.yml`.
4. Cheap fork fixes: 1.2, 1.3, 1.5, 1.6, 1.7 + 2.4 (test-dev fixture).
5. File the tracked issue covering all of Category 3; file upstream PRs/issues.
