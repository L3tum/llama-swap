---
title: Writing the cmd for a model
summary: Minimal model config using cmd and ${PORT}, plus proxy, checkEndpoint loading progress, Docker (including adopt), and llama-server's --jinja flag.
category: guides
tags: [cmd, port, proxy, model-id, check-endpoint, health-check, loading-progress, tools, tool-calling, jinja, llama-server, minimal, configuration, getting-started, docker, container, adopt, reload]
config_keys: [models.*.cmd, models.*.proxy, models.*.checkEndpoint, models.*.env, models.*.adopt, models.*.cmdStop, startPort, healthCheckTimeout]
updated: 2026-11-30
---

# Writing the `cmd` for a model

`cmd` is the only required setting on a model. It is a plain command line —
whatever you would type in a shell to start the server yourself.

Recent `llama-server` builds enable `--jinja` by default. If a model
describes a tool call in prose instead of making one, your build predates
that default — add `--jinja` to `cmd` explicitly. Without it, llama.cpp
silently ignores the request's tools array. The separate `capabilities.tools`
setting only advertises support to clients; it does not enable tool calling
in llama-server.

## Smallest working configuration

A minimal `llama-server` config must pass its assigned `${PORT}` to the
server. Omitting `--port ${PORT}` makes llama-server listen somewhere other
than llama-swap's default proxy target.

```yaml
models:
  model1:
    cmd: llama-server --port ${PORT} --model /path/to/model.gguf
```

Keep `${PORT}` in a minimal `llama-server` command. It is the host port that
llama-swap assigns and the default `proxy` uses.

## Multi-line and comments

Use a YAML block scalar (`|`) to break it up. Lines starting with `#` are
stripped before the command runs, so you can annotate flags:

```yaml
cmd: |
  llama-server --port ${PORT}
  --model /models/qwen3-8b.gguf
  --ctx-size 16384
  # only needed on builds older than --jinja's default-on change
  --jinja
  --cache-type-k q8_0
```

## The three built-in macros

| macro | expands to | available in |
| --- | --- | --- |
| `${PORT}` | a free port assigned to this model, starting at `startPort` (default 5800) | `cmd`, and anywhere else in the model once `cmd` uses it |
| `${MODEL_ID}` | the model's key from the `models` map | anywhere in the model, and in global macros |
| `${PID}` | the upstream process id | `cmdStop` only |

These names are reserved — you cannot define a macro called `PORT`, `PID` or
`MODEL_ID`.

## `proxy`: when you need it

`proxy` tells llama-swap where to send requests. It defaults to
`http://localhost:${PORT}`.

- **Used `${PORT}` in `cmd`?** Omit `proxy`. The default is correct.
- **Hardcoded a port in `cmd`?** You *must* set `proxy` to match, or llama-swap
  proxies to the wrong place and every request times out.
- **Running in a container?** Set it explicitly —
  `proxy: "http://127.0.0.1:${PORT}"` — because the port inside the container
  differs from the one outside. In `-p ${PORT}:8080`, `${PORT}` is the host
  port and `8080` is the container port.

This mismatch is the single most common configuration error. If a model starts
successfully but requests hang or return connection errors, check it first.

## `checkEndpoint`: knowing when it's ready

llama-swap polls `checkEndpoint` (default `/health`) until it returns HTTP 200,
and holds requests until then. Servers that don't expose `/health` need it
changed:

```yaml
checkEndpoint: /v1/models
```

Set `checkEndpoint: "none"` to skip health checking entirely — llama-swap then
forwards the first request immediately, which usually means it fails while the
server is still loading weights. Only use it for servers with no usable
readiness endpoint.

### Loading progress

While the server is not ready, it can report how far along it is by answering
the health check with a non-200 status and a JSON body like this:

```json
{"progress": 0.42, "message": "loading tensors 12/28"}
```

- `progress` is the fraction loaded, from `0` to `1`. Values outside that
  range are clamped, so a percentage such as `42` reads as fully loaded.
- `message` is a short description of the current step. llama-swap keeps the
  first 1024 characters.
- Either field can be left out. A body with neither, or one that is not JSON,
  is treated as a plain "not ready yet". llama-server's own loading response
  falls in this group.

The Models page and the model's detail page show the percentage, a progress
bar and the message while the model starts.

Each time the reported `progress` value changes, llama-swap restarts the
`healthCheckTimeout` countdown. The timeout then limits how long a load may go
*without progress*, not how long it may take in total, so a large model that
keeps reporting progress is never cut off. A server whose `progress` stops
changing fails with `health check timed out after ... without loading
progress`, even if its `message` keeps changing (an ETA countdown, say).

Without `progress`, the timeout works as usual: the server must return 200
within `healthCheckTimeout`. A `message` on its own is shown in the UI but
does not extend the timeout. Set `healthCheckTimeout` longer than any loading
step during which `progress` does not move.

## Environment variables

`env` injects variables into the command's environment. Each entry is one
`NAME=value` string:

```yaml
env:
  - "CUDA_VISIBLE_DEVICES=0,1"
  - "HSA_OVERRIDE_GFX_VERSION=11.0.0"
```

This is the right place for per-model GPU pinning. Note that `env` values are
part of your config file — see `guides/api-integration/api-keys-and-auth` for keeping secrets out
of it.

## Model files

llama-swap has no setting that downloads a missing GGUF from Hugging Face or
another model registry. The file must already exist, or the configured `cmd`
must fetch it before starting the inference server.

## Any OpenAI-compatible server

Nothing here is llama.cpp-specific. vLLM, SGLang, TabbyAPI, Ollama's OpenAI
endpoint and anything else that speaks the API work the same way — start it,
tell llama-swap the port, point `checkEndpoint` at something that returns 200.

If the upstream expects a different model name than your llama-swap ID, use
`useModelName` to rewrite it on the way out.

## Keeping containers alive across reloads and restarts (`adopt`)

A config reload normally stops every running model and starts it again with
the new config. For models started with `docker run` (or `podman run`), the
container itself is disposable: the work that is expensive is the model
loading into VRAM, and `docker stop` throws that away.

`adopt: true` changes the reload behavior. When llama-swap starts up — on a
fresh start or a reload — it inspects the container the model's `cmd` would
create (by `--name`, or by the ID written to `--cidfile`). If that container
exists and its spec matches the config (image, `-e` env var names — the
values are never compared, because they may be secrets —, `-p` port
bindings, `-v` volumes, and the entrypoint/command args when present in
`cmd`), llama-swap attaches to it instead of running `cmd`. A **running**
container is attached directly; a container in **exited** or **created** state
(e.g. after a host reboot, which leaves previously-running containers
"exited") is started first and then attached — the same fresh model load a
cold start would do, without the "container name already in use" collision a
new `docker run` would hit. The attach is a
`docker wait` on the container: the container's lifetime, not the client's,
becomes the model's lifetime. On a reload the old server's docker client is
killed *without* running `cmdStop`, so the container keeps serving. The same
applies when llama-swap itself shuts down (Ctrl-C or SIGTERM): adopt-enabled
models are detached instead of stopped, so the container keeps running and
the next startup adopts it — a restart attaches to the still-serving
container in about a second instead of cold-starting the model.

```yaml
models:
  qwen:
    cmd: |
      docker run --name ${MODEL_ID}
      --init -p ${PORT}:8080 -v /models:/models
      ghcr.io/ggml-org/llama.cpp:server
      --model /models/qwen.gguf
    proxy: "http://127.0.0.1:${PORT}"
    cmdStop: docker stop ${MODEL_ID}
    adopt: true
```

Models that set the flag carry an **adopt** badge on the models dashboard and
the model page. It reports the configured intent — it does not say whether an
attach succeeded on this startup.

Set `cmdStop: docker stop ${MODEL_ID}` (or run with `--rm`) so an unload or
a reload that changes the container's identity actually stops the container:
without it, llama-swap only kills the `docker` client process, and the
container keeps running with its VRAM.

What goes wrong:

- **The config fails to load** when `adopt: true` but `cmd` is not a
  `docker run` / `podman run` command, or has neither `--name` nor
  `--cidfile`. Fix the `cmd`, not the flag. The error names the token it
  read as the image: docker takes options only *before* the image, so
  anything after it is the container's command and a `--name` placed there
  is invisible. The same misread happens when a value-taking option is
  spelled with its value in a form the parser could not follow — prefer
  `--name=m1`-style spacing and keep `--net host`, `--pod mypod` and friends
  ahead of the image.
- **No matching running container?** The model simply starts normally with
  `cmd`. Adoption declines are logged with the reason
  ("adoption declined: ..."); they never block startup.
- **The container keeps running after llama-swap exits.** On llama-swap
  shutdown, adopt-enabled models are detached — `cmdStop` is not run — so
  the container keeps holding its VRAM until the next startup adopts it or
  you stop it yourself (`docker stop ${MODEL_ID}`). If you want llama-swap
  exiting to unload the model, drop `adopt: true`.
- **The config changed something the match checks** (image, port,
  volume, args, or an env var's *name*)? Adoption declines and the old
  server stops the container via `cmdStop`; the model cold-starts in the
  container the new config describes. This is deliberate: llama-swap
  never patches a running container to fit a new config. Changing only
  an env var's *value* does not decline — matching is by name, because
  values may be secrets — so the adopted container keeps serving with
  its old value until the next cold start.
- **The host rebooted (or the docker daemon restarted) while the container
  was running?** The daemon leaves previously-running containers "exited"
  (exit code 255). llama-swap adopts them and starts them when the model's
  attach runs, so the model comes up as if it had cold-started — without
  the "container name already in use" failure a fresh `docker run` would
  hit against the old container. `--rm` containers never reach this state:
  the daemon removes them at its startup, so the model cold-starts instead.
- **`--rm` works fine** for the reload case: a reload never runs
  `cmdStop`, so the container is not stopped or removed. It does mean an
  unload (TTL or manual) removes the container, so the next request
  cold-starts it — same as any `--rm` model today.
- **The container's identity changed** (`--name` or `--cidfile`) between
  reloads? The new server adopts the *new* identity, finds nothing, and
  cold-starts. The old container keeps running unmanaged — nothing runs
  `docker stop` on it unless the old server's `cmdStop` does — and it holds
  its VRAM until you stop it.
- **`${PID}` in `cmdStop` is the client's PID** for adopted models: once
  attached, the tracked process is the `docker wait` client, not the
  container. `kill ${PID}`-style stop commands kill the client; target the
  container by name (`docker stop ${MODEL_ID}`) instead.
- **The attach failed but the container is still running?** If the
  container was already broken when llama-swap attached to it (crashed
  app inside `--init`, failed model load), the attach health check times
  out. llama-swap deliberately does *not* stop the container — it belongs
  to whoever started it — so the container keeps running and keeps owning
  its name: every subsequent start runs the model's `docker run` and
  fails with "container name already in use" until you remove it.
  Recovery is manual, and only removing the container releases the name:
  `docker stop <name>` leaves the container (and its name) in place, so
  use `docker rm -f <name>` — the container is still running in this
  scenario, so the force flag is required; plain `docker rm <name>` works
  once it has been stopped. Then the model cold-starts normally.
  llama-swap logs this situation with the exact removal command.

**Adopted containers can keep running with no one watching.** On a
config reload and on llama-swap's own shutdown, llama-swap detaches from
adopted containers instead of stopping them — it kills only the local
`docker wait` client and never runs `cmdStop` — so the container keeps
running and holding its VRAM until the next startup adopts it or you stop
it by hand (`docker stop <name>`). If a model must not outlive
llama-swap, drop `adopt: true`.

Adoption happens once, at server construction. After that the model behaves
like any other: `ttl` unloads it by running `cmdStop` as usual, and manual
unload is unchanged — the only exception being llama-swap's own shutdown,
which detaches adopt-enabled models (no `cmdStop`) so the next startup can
adopt the still-running container.

## Related

- `reference/config/models` — every model setting, annotated
- `guides/configuration/macros` — cutting repetition out of long commands
- `guides/model-runtime/troubleshooting-model-wont-load` — when it doesn't start
