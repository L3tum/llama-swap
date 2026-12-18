# Plan: per-model `adopt` flag — attach to running Docker containers across reloads and restarts

Status: FINAL (all user decisions incorporated)

> **Superseded (2026-11-30): shutdown semantics.** This plan decided that a
> full llama-swap shutdown stops models the usual way (running `CmdStop`),
> so with the recommended `cmdStop: docker stop ${MODEL_ID}` + `--rm`
> setup nothing was left to adopt after a restart. llama-swap's shutdown
> path now passes `Server.AdoptModelIDs()` to `ShutdownWithDetach`: on a
> full shutdown, adopt-enabled models are **detached** (client killed
> without `cmdStop`) so the container keeps running for the next startup to
> adopt. Unloads (TTL/manual) and reloads are unchanged. See
> `docs/kb/guides/model-runtime/writing-cmd.md`.
>
> **Superseded (2026-11-30): "running"-only adoption.** This plan decided
> to attach only to containers whose inspect state is "running". That
> leaves the force-restart case broken: a host reboot or daemon restart
> leaves a previously-running container "exited" (exit code 255 — moby
> `daemon/daemon.go` startup restore + `container/state.go StateString`),
> and a fresh `docker run --name <id>` then fails with "container name
> already in use", so the model cannot start at all until the stale
> container is removed by hand. Adoption now also accepts containers in
> state "exited" or "created" whose spec matches, with the attach running
> `<binary> start <id>` before `<binary> wait <id>` (idempotent: `docker
> start` succeeds as a no-op on an already-running container). `--rm`
> containers never reach this branch: the daemon removes them at its
> startup, so the model cold-starts instead.

## Implementation notes (post-review fixes)

The themed code review of this implementation found issues; the following
fixes were applied on top of the design above:

- **Detach now interrupts an in-flight start.** `ProcessCommand.run()` also
  reads `detachCh` while `doStart` is in flight (inner select). Without
  this, `Detach()` on a `StateStarting` model blocked until the load
  settled, stalling the old-server shutdown — and the whole reload — for
  as long as the load lasted (worst case: forever, permanently disabling
  hot reload). The start is cancelled, the child (if it reached exec) is
  killed without `CmdStop`, and both requests are answered.
- **A failed adoption start never runs `CmdStop`.** A health-check timeout
  during the `docker wait` attach, or an abort caused by the detach above,
  kills only the local client (`killProcessNoStop`). The container belongs
  to the previous server generation (or the user); stopping it would
  destroy an in-flight load this generation does not own.
- **Eager attach respects the pause gate.** `applyAdoption` skips the
  background `EnsureReady` while inference is paused; the model starts
  lazily on resume (the one-shot `adoptArmed` flag makes this trivial).
- **Command preprocessing has one implementation.** `cmdutil`
  exports `SplitCommand`; `config.SanitizeCommand` delegates to it, so
  what adoption matches against and what actually executes can never
  diverge. `ParseRun` keeps the binary as written (path-qualified
  `/usr/local/bin/docker` works) and validates on the base name.
- **Adoption decline reasons never log env values.** `RunSpec.Matches`
  compares env by key only and reports key-only reasons, so secrets in
  `-e VAR=value` cmd lines do not leak into decline logs.
- **GPU attribution uses the runtime binary.** VRAM-to-container PID
  resolution passes the cmd's binary (`docker` or `podman`) through to
  `inspect`, so podman models are attributed like docker ones.
- **The attach binds to the verified container ID, not the name.**
  `evaluateAdoption` captures the container's inspect "Id" at plan time
  and passes it through (`process.Adoption.ContainerID`); `doStart` runs
  `<binary> wait <id>`. Between plan and attach (the pause-gated window
  can be long), a stopped same-named container replaced by a *different*
  container under that name can no longer be attached without
  re-verification — container IDs are never reused.
- **Attach failure logs the recovery command.** When the attach fails on
  its own merits (health timeout, crashed container) rather than being
  interrupted by a detach, llama-swap warns with the container reference
  and an explicit `docker rm -f` command, since the container then keeps
  owning its name (the dead end described in "How it works" below).
- **Planning uses the server shutdown context.** `planAdoption` takes the
  server's shutdown context instead of `context.Background()`, so Ctrl-C
  during startup interrupts in-flight inspects instead of waiting up to
  10s each.
- **Test hardening.** The argv-log read in `TestServer_NewAppliesAdoption`
  now polls with a deadline (a single read raced the child shell's first
  echo); the polling loop is a shared `waitForDockerLog` helper.
  `AdoptionPlan` was unexported (it never left `internal/server`).

## Feature

New optional per-model setting `adopt` (bool, default `false`). When `adopt:
true` and the model's `cmd` is a `docker run` (or `podman run`) command,
llama-swap checks the config against a running docker container with the
model's container name. On match, it **adopts** the container: the new
server attaches to it (`docker wait <container>` as the tracked process)
instead of stopping and re-running it. This happens both on **config reload**
(`-watch-config` / SIGHUP) and at **fresh startup** (container already
running, e.g. llama-swap was restarted while the model container kept
serving).

### User decisions (asked this session)

| Question | Decision |
| --- | --- |
| Scope | Reload **and** fresh startup |
| On spec mismatch / container missing / docker unavailable | **Fall back to stop + restart** (today's behavior), log the reason. Adoption never breaks a reload |
| Comparison strictness | Image + `-e` env + `-p` ports + `-v` volumes + explicit `--entrypoint`/cmd args. Every explicitly-set item in the config must be reflected in the container |
| Eligible states | Any **running** container (covers llama-swap models in StateReady and StateStarting alike) |
| `adopt: true` on non-docker cmd | **Config load error** (strict validation) |

## How it works (design)

### Core mechanic: adoption = "first start runs `docker wait` instead of `docker run`"

For an adopted model, the new server's `ProcessCommand` does not execute the
model's `docker run` cmd on its first start. It runs
`docker wait <container>` (or `podman wait`) as the tracked child process:

- `docker wait CONTAINER` blocks until the container stops, then prints its
  exit code (docs.docker.com — verified). For an already-running container
  this just tracks its lifetime; for a stopped/missing container it returns
  immediately.
- Readiness uses the existing health-check polling in `doStart` — the
  container is already serving, so it passes in one poll (~1s).
- When the container later stops (TTL unload, swap eviction, manual unload,
  llama-swap shutdown, or the container dying on its own), `docker wait`
  exits → the process state machine observes the exit exactly like today
  (StateStopped; next request cold-starts with the normal `docker run`).
- **Stop semantics are unchanged**: `Stop()` still runs `CmdStop`
  (`docker stop ${MODEL_ID}`) → container stops → `docker wait` exits.
- Adoption is one-shot: the `docker wait` substitution happens only for the
  first start of that process instance. After any stop, subsequent starts
  run the normal `docker run` cmd.
- Attach failure semantics **differ** from a normal start failure
  (the original design ran `CmdStop` here; reversed during review — see
  "Implementation notes" above): if the health check times out during
  attach, or the container dies, only the local `docker wait` client is
  killed — `CmdStop` is *never* run, because the container belongs to the
  previous server generation or the user, not to this start. Known dead
  end: if the container is broken (crashed app, failed model load) it
  keeps running and keeps owning its name, so every subsequent start
  fails with "container name already in use" until it is manually
  removed (`docker stop` / `docker rm -f`). llama-swap logs the recovery
  command when this happens.

### Reload coordination

```
reload():
  newSrv = server.New(newCfg)          # server.New plans+applies adoption
                                       # (inspect → match → mark → attach)
  detach = server.DetachAdoptions(old, newSrv)   # adopted IDs still running in old
  swap activeSrv
  old.ShutdownWithDetach(shutdownTimeout, detach)
    ├─ detach-set models: ProcessCommand.Detach()
    │    = SIGTERM the local `docker run` client only, never runs CmdStop
    │    (killing the docker run client does NOT stop the container —
    │     verified against docker forums + repo docs)
    └─ all other models: Stop() as today (CmdStop → docker stop)
```

Killing the old `docker run` client is required: otherwise it stays
attached to the container's stdout for the life of llama-swap (resource
leak). In-flight requests being proxied by the old server survive the
detach (proxy handlers do not depend on the child process), same as today's
stop.

### Startup coordination

`server.New` plans and applies adoption **before** `s.startPreload()` (which
is the last step of `server.New` today). This ordering matters: preload
issues `EnsureReady`, and an adopted model must have its adopt flag set
before any start can begin, or the normal `docker run` would hit
"container name already in use". No changes needed in `main()`.

### Spec comparison (new config vs running container)

From the model's `cmd` (macro-expanded, shlex-split) parse a `RunSpec`:
binary (docker|podman), `--name`, `--cidfile`, image (first non-flag arg
after `docker run`), `--entrypoint` (and whether explicitly set), trailing
command args, `-e/--env` pairs, `-p/--publish` bindings, `-v/--volume`
binds. (`docker inspect --format json <ref>` gives the container's
`.Config.Image`, `.Config.Env`, `.Config.Entrypoint`, `.Config.Cmd`,
`HostConfig.PortBindings`, `HostConfig.Binds`, `State.Status`,
`State.Pid`.)

Match rule — every explicitly-set item in the spec must hold in the
container:

1. `State.Status == "running"` (eligibility).
2. `.Config.Image == spec.Image` (string equality).
3. Each spec `K=V` from `-e` present in `.Config.Env` (container env also
   contains the image base env, so subset check).
4. Each spec `-p hostPort:containerPort[/proto]` binding present in
   `HostConfig.PortBindings["containerPort/proto"]` (host IP ignored —
   docker normalizes it).
5. Each spec `-v` bind present in `HostConfig.Binds`.
6. Entrypoint: compared only when the spec explicitly sets `--entrypoint`
   (image defaults can't be known without pulling the image). Same for
   trailing cmd args vs `.Config.Cmd`: compared only when the spec has
   trailing args.

Not compared (documented in the guide): `--gpus`, `--rm`, `--network`,
shm-size, labels, and the model config's `env:` list (that sets the
`docker run` **client** process environment, not the container's).

Container identity: `--name` value, else `--cidfile` contents. Both absent
→ validation error (see below).

### Config validation (load-time, strict per user decision)

`adopt: true` requires, or config loading fails with a clear error:

- `cmd` parses as `docker run ...` or `podman run ...` (binary basename
  check, `run` subcommand, image present).
- `--name` or `--cidfile` present (container must be identifiable).

Validation runs in the per-model loop in `internal/config/load.go`
(after macro expansion, so `${PORT}`/`${MODEL_ID}` are concrete).

### Eager attach

After marking an adopted model's process, the server starts a background
`EnsureReady(shutdownCtx, healthCheckTimeout)` so the model reports ready
immediately (UI shows it loaded, first request is not slowed). At reload
the container is already serving, so this resolves in ~1s. Bounded by the
server's shutdown context.

## Files to change

### New: `internal/dockerutil/dockerutil.go` (+ tests)

```go
type RunSpec struct {
    Binary      string   // "docker" or "podman"
    Name        string   // --name
    CIDFile     string   // --cidfile
    Image       string
    Entrypoint  []string
    HasEntrypoint bool   // --entrypoint was explicitly present
    Cmd         []string // trailing args after the image
    Env         []string // K=V from -e/--env
    Ports       []string // raw -p/--publish values
    Volumes     []string // raw -v/--volume values
}

func ParseRun(cmd string) (*RunSpec, error)      // error: not docker/podman run
func (s *RunSpec) ContainerRef() (string, error) // name, else cidfile contents

type Container struct {
    ID, Name, Image string
    Env, Entrypoint, Cmd []string
    PortBindings map[string][]PortBinding // "8080/tcp" -> [{HostIP, HostPort}]
    Binds  []string
    Status string // State.Status
    PID    int
}

func Inspect(ctx context.Context, binary, ref string) (*Container, error)
// runs `<binary> inspect --format json <ref>` (array response), 10s timeout

func (s *RunSpec) Matches(c *Container) (bool, string)
// spec-only comparison (no status check); returns first failing check
```

`ParseRun` mirrors `config.SanitizeCommand`'s preprocessing (comment lines,
trailing backslashes, shlex via `github.com/billziss-gh/golib/shlex` —
already a dependency) without importing config (keeps config → dockerutil
import direction only). Option-value table (`dockerRunOptionTakesValue`)
moves here from `internal/server/gpu_vram.go` and is the single source of
truth.

### `internal/config`

- `model_config.go`: `Adopt bool \`yaml:"adopt"\`` on `ModelConfig`
  (no default needed — false zero value).
- `load.go`: in the per-model validation loop (sorted model IDs), when
  `modelConfig.Adopt`:
  - `dockerutil.ParseRun(modelConfig.Cmd)` must succeed → else
    `model %s: adopt: true requires cmd to be a docker run or podman run command`
  - `spec.ContainerRef()` must succeed → else
    `model %s: adopt: true requires --name or --cidfile in cmd`
- Tests: `TestConfig_Load_Adopt...` cases in `load_test.go`.

### `internal/process`

- `process_command.go`:
  - Fields: `adoptMu sync.Mutex` guarding `adoptArmed bool`,
    `adoptBinary string`, `adoptRef string` (set once before first start).
  - `AdoptContainer(binary, ref string)`: arm the one-shot attach.
  - `doStart`: after `args := p.config.SanitizedCommand()`, if armed →
    consume and substitute `args = []string{binary, "wait", ref}` + info log
    "attaching to existing container %q". Everything else (env, health
    check, abort, premature-exit, stop-during-start) stays as-is.
  - New `detachCh chan detachReq` + run-loop case + public
    `Detach() error`: kill the tracked child's process group directly
    (SIGTERM via existing `terminateProcessTree`, bounded wait, then
    `killProcessTree`), **never running CmdStop**, transition to
    StateStopped. No-op success when already stopped. (Mirrors the
    Stop() request-channel pattern.)
  - New exported interface `Detacher { Detach() error }` (process.go) —
    keeps the `Process` interface stable.
- Tests: `process_command_adopt_test.go` (fake `docker` script on PATH —
  see Tests below).

### `internal/router`

- `base.go`:
  - `shutdownReq` gains `detach map[string]bool`.
  - `handleShutdown`: in the parallel Stop loop, models in the detach set
    go through `p.(process.Detacher).Detach()` (fall back to `Stop` when
    the process doesn't implement Detacher).
  - New `ShutdownWithDetach(timeout time.Duration, detach []string) error`
    on baseRouter (sends the extended request); `Shutdown(timeout)`
    delegates with an empty set.
- `router.go`: `LocalRouter` interface gains
  `ShutdownWithDetach(timeout time.Duration, detach []string) error`.
  (Group/Matrix/Capacity inherit via `*baseRouter`; no per-router code.)
- Peer router: unaffected (detach set is local-model IDs only).
- Test: router-level shutdown-with-detach test following existing router
  test scaffolding.

### `internal/server`

- New `adoption.go`:
  ```go
  type AdoptionPlan struct {
      Adopted  map[string]*dockerutil.RunSpec // modelID -> spec (ref via spec.ContainerRef())
      Declined map[string]string              // modelID -> reason (logged)
  }
  func planAdoption(cfg config.Config, logs *logmon.Group) *AdoptionPlan
  // for each sorted model ID with Adopt: ParseRun -> ContainerRef ->
  // Inspect -> status running? -> Matches -> Adopted or Declined(reason)
  // Inspect failure (no docker, no container, daemon down) = Declined + warn log.
  // Never fails the server.

  func DetachAdoptions(oldSrv, newSrv *Server) []string
  // newSrv's adopted IDs whose old-server process is StateReady or
  // StateStarting (oldSrv.local.RunningModels()).
  ```
- `server.go`:
  - `Server` gains `adoption *AdoptionPlan` + accessor
    `AdoptionPlan() *AdoptionPlan`.
  - In `New`, after router construction and **before `s.startPreload()`**:
    run `planAdoption`, mark processes via
    `local.GetProcess(id).(*process.ProcessCommand).AdoptContainer(...)`,
    start the eager-attach goroutine (`EnsureReady` with `s.shutdownCtx`,
    timeout = cfg.HealthCheckTimeout seconds, minimum per existing rules).
  - `Server.ShutdownWithDetach(timeout time.Duration, detach []string)
    error`: like `Shutdown`, but the local router goes through
    `ShutdownWithDetach`; peer router uses plain `Shutdown`. Idempotent
    like `Shutdown` (same `shuttingDown` CAS).

### `llama-swap.go`

- `reload()`: after `server.New(newCfg, ...)`, compute
  `detach := server.DetachAdoptions(old, newSrv)`; after the `activeSrv`
  swap, call `old.ShutdownWithDetach(shutdownTimeout, detach)` instead of
  `old.Shutdown(shutdownTimeout)`. Nothing else changes (startup path is
  covered inside `server.New`).

### Schema + generated docs

- Root `config-schema.json`: new property under
  `models.*.additionalProperties.properties`:
  ```json
  "adopt": {
      "type": "boolean",
      "default": false,
      "description": "On config reload or startup, attach to an already-running docker/podman container that matches this model's cmd instead of stopping and re-running it. Requires cmd to be a docker run or podman run command with --name or --cidfile."
  }
  ```
- `docs/config.example.yaml`: add `adopt: true` (with a comment block) to
  the existing `docker-llama` example.
- `go generate ./docs` to refresh `docs/config-schema.json`
  (`TestDocs_GeneratedFilesAreCurrent` enforces this).

### Documentation

- New KB guide `docs/kb/guides/model-runtime/docker-adopt.md` (frontmatter
  per `docs/kb/README.md`: `title`, `summary`, `category: guides`, `tags`,
  `config_keys: [models.*.adopt, models.*.cmd, models.*.cmdStop]`,
  `updated:`). Content: what adopt does; when to use it (expensive
  container cold starts; llama-swap restarts); requirements (`--name
  ${MODEL_ID}` or `--cidfile`, `--rm` recommended, `cmdStop: docker stop
  ${MODEL_ID}` recommended); what gets compared (and what doesn't, e.g.
  `--gpus`, client-side `env:`); mismatch/decline behavior (fallback + log
  line); how adoption interacts with unload/swap/shutdown (CmdStop still
  stops the container); Podman works with the same settings.
- `README.md`: one bullet under Customization next to the Docker/Podman
  line, e.g. "Adopt already-running Docker containers across config
  reloads and restarts with `adopt`".
- `docs/kb/guides/model-runtime/writing-cmd.md`: one-line cross-reference
  to the new guide where it discusses `cmdStop`/docker.

## Edge cases (handled)

| Case | Behavior |
| --- | --- |
| Container running, spec matches | Adopted (reload + startup) |
| Container running, spec mismatch (image/env/port/vol/entrypoint/cmd changed) | Declined with reason in log; normal stop+restart |
| Container not running / doesn't exist | Declined; normal `docker run` start (with `--rm` the usual model convention, nothing conflicts) |
| docker CLI missing / daemon down | Declined + warn; normal start (which will itself fail as today) |
| Model was StateStarting at reload (mid-load) | Container is running → adoptable; new server attaches and keeps waiting for the load to finish |
| Old model was already Stopped at reload but a matching container runs (external start) | Adopted; nothing to detach |
| Model removed from config on reload | Old server stops it normally (docker stop); container gone |
| Model renamed on reload | Old container stopped by old server's CmdStop; new ID adopts only if a matching container with the new name runs |
| `${PORT}` reassignment after adding/removing models | `-p` bindings differ → mismatch → decline → restart (correct) |
| Container dies on its own while adopted | The `docker wait` client exits → StateStopped. The dead container still owns its name, so the next normal start fails with "container name already in use" until it is removed — llama-swap logs an actionable warning with the exact `docker rm <name>` recovery command when the attach client exits |
| Health check times out during attach | Only the local `docker wait` client is killed; CmdStop never runs (the container is not this start's to stop). If the container is broken it keeps running and owning its name — remove it manually to escape the "name already in use" dead end (see the KB guide's "What goes wrong") |
| Rapid double reload | Existing `reloading` guard; second reload re-plans against the now-active server |
| `adopt: true` on non-docker cmd / without `--name`/`--cidfile` | Config load error (strict, per decision) |
| Windows | docker CLI + taskkill-based tree termination already platform-aware; adopt works via the same helpers |
| Podman | Same code path; binary taken from `cmd` (`podman wait`, `podman inspect`) |

## Tests

Unit (new package `internal/dockerutil`):
- `TestDockerUtil_ParseRun_*`: table — docker/podman, path-qualified binary,
  `--name`/`--cidfile`, multiple `-e`/`-p`/`-v`, `--entrypoint`, trailing
  args after image, `--` separator, multi-line cmd with `|` comments and
  backslash continuation; rejections: non-docker cmd, `docker exec`,
  `docker run` without image, empty.
- `TestDockerUtil_ContainerRef_*`: name preferred over cidfile; cidfile
  contents read from disk; neither set → error.
- `TestDockerUtil_Inspect_*`: fake `docker` executable (shell script in
  `t.TempDir()` prepended to PATH) emitting fixed inspect JSON;
  "no such container" → error; JSON parse.
- `TestDockerUtil_Matches_*`: table — full match; image mismatch; missing
  env var; env value difference; missing port binding; host-port
  difference; missing volume; entrypoint mismatch only when explicit;
  spec cmd args vs container Cmd.

`internal/process` (`process_command_adopt_test.go`, Unix-only docker-script
tests skip on Windows like existing platform-specific tests):
- `TestProcessCommand_AdoptFirstStartUsesWait`: fake docker logs its argv →
  first start is `<binary> wait <ref>`, second start (after stop) is the
  original cmd.
- `TestProcessCommand_AdoptedProcessExit`: sentinel file makes `docker
  wait` exit → StateStopped.
- `TestProcessCommand_AdoptedStopRunsCmdStop`: `Stop()` on an adopted-ready
  process → `docker stop` sentinel created → StateStopped.
- `TestProcessCommand_AdoptFallbackAfterWaitExit`: `docker wait` returns
  immediately → "exited prematurely" → StateStopped → next `EnsureReady`
  runs the original cmd (assert via fake-docker argv log).
- `TestProcessCommand_Detach`: process running (fake `docker run` = long
  sleep); `Detach()` → child killed, **no** `docker stop` sentinel,
  StateStopped. Detach on stopped process = no-op success.
- `TestProcessCommand_AdoptedHealthTimeoutSkipsCmdStop`: attach armed,
  upstream port never healthy (healthCheckTimeout short) → abort path
  kills only the local client, **never** runs CmdStop (the container is
  not this start's to stop — semantics reversed during review, see
  "Implementation notes").

`internal/router`:
- Router-level test (following existing group/base test scaffolding):
  `ShutdownWithDetach` with two models — detached model's child dies without
  its CmdStop side-effect file; non-detached model's CmdStop side-effect
  file appears.

`internal/config`:
- `TestConfig_Load_AdoptValid` (docker run + `--name` OK),
  `TestConfig_Load_AdoptNonDockerCmdFails`,
  `TestConfig_Load_AdoptMissingNameFails`.

`internal/server`:
- `TestServer_PlanAdoption_AdoptsMatchingContainer` /
  `_DeclinesMismatchedContainer` / `_DeclinesMissingContainer` (fake docker
  script + config fixtures).
- `TestServer_NewAppliesAdoption`: after `server.New` with a matching
  container, the model process reaches StateReady without executing the
  model's `docker run` cmd (fake docker argv log), and eager attach worked.
- `TestServer_ShutdownWithDetach_DetachesNamedModels`.
- `TestServer_DetachAdoptions`: intersection of new-server adoption plan
  and old-server running states (Ready and Starting in; Stopped out).

Verification: `make test-dev` after Go changes, `make test-ui` untouched
(no UI changes), `make test-all` before commit; `gofmt -w` on touched
files.

## Manual verification (end-to-end)

1. Docker model in config:
   ```yaml
   models:
     test-llm:
       adopt: true
       cmd: |
         docker run --name ${MODEL_ID} --init --rm -p ${PORT}:8080
         ghcr.io/ggml-org/llama.cpp:server --model /models/qwen.gguf
       cmdStop: docker stop ${MODEL_ID}
   ```
2. `llama-swap -config ... -watch-config`; request the model → container
   starts normally (nothing running at plan time → decline → normal start).
3. Reload with an unrelated config change (e.g. `logLevel`) → logs show
   "attaching to existing container"; `docker ps` shows the container
   never restarted; model keeps serving; `docker inspect` start time
   unchanged.
4. Reload with a changed `-e` env in cmd → log shows decline reason;
   container stopped and restarted (start time changes).
5. Kill llama-swap (SIGKILL) while the model container runs → restart
   llama-swap → model adopted at startup, ready in ~1s without cold start.
6. Unload the adopted model (`/api/models/unload/<id>`) → container
   stopped; next request cold-starts via `docker run`.

## Out of scope (unless requested)

- UI "adopted" badge / dedicated event (state flow uses existing
  Starting→Ready events; a `ModelAdoptedEvent` could be added later).
- Comparing host-resource options (`--gpus`, `--network`, shm-size).
- Adopting containers whose names llama-swap cannot determine (no
  `--name`/`--cidfile`).
- `adopt` for peers or non-docker backends.

## Risks / notes

- `docker inspect` JSON fields used (`Config.Image/Env/Entrypoint/Cmd`,
  `HostConfig.PortBindings/Binds`, `State.Status/Pid`) are stable across
  current docker/podman versions.
- Adoption planning adds one `docker inspect` per adopt model to server
  construction (bounded by an inspect timeout; declined models are
  unaffected).
- The detach path must never run CmdStop — the single most important
  invariant of the feature; covered by a dedicated test.

## Implementation status (this session)

Implemented end-to-end; `make test-all` (go test -race ./internal/... ./docs/... ./docbot/...) passes:

- `internal/dockerutil/` (new): `RunSpec`, `ParseRun`, `ContainerRef`,
  `Inspect`, `Matches`, `runOptionTakesValue` (moved here from gpu_vram.go
  as the single source of truth).
- `internal/config`: `ModelConfig.Adopt` + load-time `validateAdoption`
  (strict: docker/podman run cmd with `--name` or `--cidfile`).
- `internal/process`: `AdoptContainer` (one-shot `docker wait` substitution
  in `doStart`), `Detach` (run-loop case kills the tracked child without
  CmdStop), `Detacher` interface.
- `internal/router`: `baseRouter.ShutdownWithDetach` + `LocalRouter`
  interface method; detach branch in `handleShutdown` with Stop fallback.
- `internal/server`: `adoption.go` (`planAdoption`, `applyAdoption`,
  `DetachAdoptions`); `Server.New` plans +
  applies adoption before `startPreload`; `Server.ShutdownWithDetach`.
- `llama-swap.go` `reload()`: computes `server.DetachAdoptions(old, newSrv)`
  and calls `old.ShutdownWithDetach(shutdownTimeout, detach)`.
- Docs: `config-schema.json` + generated `docs/config-schema.json`
  (`go generate ./docs`), `docs/config.example.yaml` (docker-llama example),
  README bullet, KB guide section "Keeping containers alive across reloads
  (adopt)" in `docs/kb/guides/model-runtime/writing-cmd.md` (extended the
  existing guide rather than creating a new file, per docs/kb/README.md
  guidelines; frontmatter tags/config_keys updated).
- Tests: dockerutil (6), config `TestConfig_AdoptValidation` (6 subtests),
  process `process_adoption_test.go` (3), router
  `TestBaseRouter_ShutdownWithDetach`, server `adoption_test.go`
  (`TestServer_DetachAdoptions`, `TestServer_PlanAdoption`,
  `TestServer_NewAppliesAdoption`), `TestServer_DockerContainerRefs`
  updated for name-over-cidfile precedence.

Remaining (requires a machine with docker): the "Manual verification
(end-to-end)" steps above.
