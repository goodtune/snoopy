<p align="center">
   <img src="assets/snoopy-500.jpg" width="200" />
</p>

# Notes for contributors and agents

`README.md` is the single user-facing document (what Snoopy is, install,
flags, security, upgrading). This file covers how
the repository is put together and the conventions to follow. Do not
duplicate README content here.

## Layout

| Path | What lives there |
| --- | --- |
| `server/` | Go module root (`go.mod`, `main.go`, tests, `.golangci.yml`, all units and example configs); one module, four binaries |
| `server/main.go` | `realMain`/`run` (session bus connections), `record` (everything else, with `screencaster` and `sessionEvents` injected), `feedCamera` (follower, sender and stale monitor; only with a camera socket) |
| `server/follow.go` | `frameFollower`: one ffmpeg per segment decodes the growing recording for the live view; reopens a replaced file |
| `server/mp4tail.go` | `tailRecording`/`tailMP4`: feeds a growing recording to that ffmpeg's pipe, with MP4 fragments put index first |
| `server/stale.go` | `staleMonitor`: warns when the recording grows but the live picture does not change |
| `server/config.go` | Flags and their `SNOOPY_*` env defaults (`envDefaults`, incl. `bool`), managed mode (`loadManagedFile`, pure `resolveConfig`), settings that no longer exist (`removedFlags`) |
| `server/record.go` | Screencast loop (`recordLoop`, `recorder.begin`/`answered`, `screencaster`), restart/backoff and stall detection |
| `server/cleanup.go` | `cleaner` and `savedLog`: with `-keep-recordings=false`, deletes a recording once snoopy-camera has reported all of it as saved |
| `server/oldpictures.go` | `removeOldPictures`: at startup, in the background, deletes the web page's pictures that versions before 0.7.0 left in `~/.cache/snoopy/images`; only names they used |
| `server/events.go` | Session events (`sessionEvents`): lock/unlock, resume, screencast `Error`, from D-Bus signals |
| `server/greeter.go` | Session check at startup: greeter-only or text-only (`tty`) sessions mean exit 0 (pure `greeterOnly`/`textOnly`/`skipReason` over `userSessionSource`, backed by `internal/attest/logind`) |
| `server/instruments.go` | The recorder's log, metrics and telemetry setup (`startTelemetry`) |
| `server/internal/telemetry` | OpenTelemetry for all four binaries: `Setup` (`OTEL_*` variables, OTLP/HTTP exporters), the slog handlers, `scrub`, the attribute allow list, HTTP helpers; `telemetrytest` records it in memory for tests |
| `server/snoopy.service` | systemd **user** unit, installed to `/usr/lib/systemd/user/`; reads optional `EnvironmentFile`s `/etc/snoopy/snoopy.conf` and `%h/.config/snoopy/snoopy.conf` |
| `server/snoopy.conf.example` | Commented `SNOOPY_*` settings; packaged to `/usr/share/doc/snoopy/` and at the tarball root |
| `server/internal/envfile` | Parser for systemd `EnvironmentFile=` syntax, shared by the recorder (managed file) and the attestor (`attest.conf`, recorder config) |
| `server/cmd/snoopy-attest/` | Attestor CLI: `run`, `keygen`, `pin`, `check`, `-version`; exit 0 ok, 1 runtime error, 2 usage/config error |
| `server/internal/attest/` | Attestor config (`SNOOPY_ATTEST_*`), checks (`checks.go`), state machine (`state.go`), service loop, frame check |
| `server/internal/attest/{procfs,logind,pki,heartbeat}` | Injectable `/proc` reader (+ `procfstest` fake trees), logind client, device key/cert and SPKI pin, heartbeat v1 client |
| `server/snoopy-attest.service` | systemd **system** unit, installed to `/usr/lib/systemd/system/`, never enabled by the package; reduced capabilities and sandbox |
| `server/attest.conf.example` | Commented `SNOOPY_ATTEST_*` settings; packaged to `/usr/share/doc/snoopy/` and at the tarball root |
| `server/cmd/snoopy-hub/` | Hub CLI (`realMain`, `-version`); exit 0 on signal/-help/-version, 1 runtime error, 2 usage/config error |
| `server/internal/hub/` | Hub config (`SNOOPY_HUB_*`, `ParseConfig`, its own `envDefaults` mirroring the recorder's), TLS (self-signed generation/reuse, file reload), `Run` (listeners, HTTP→HTTPS redirect, wiring) |
| `server/internal/hub/discovery` | `Browser` interface, `Supervise` (backoff, `Reset` on failure), Avahi D-Bus browser (`ServiceBrowserNew`/`ResolveService` behind the `avahiBus` interface), `ParseTXT` |
| `server/internal/hub/registry` | Service registry (sightings deduplicated by name+host, IPv4 preferred, `ID` slugs, change subscriptions), `ParseStatic`, health `Prober`, the no-redirect HTTP client |
| `server/internal/hub/upstream` | One SSE connection per online desktop, newest-frame cache (size cap), fan-out to subscribers, image fetch (`ValidImageName`) |
| `server/internal/hub/web` | Routes, API, SSE, auth and security headers; `ui/` holds the embedded templates, `hub.js`, `hub.css` (vanilla, no build step) |
| `server/internal/hub/hubtest` | Fake snoopy desktop (`httptest`) for the hub's tests |
| `server/snoopy-hub.service` | systemd **system** unit (`DynamicUser=yes`, `CAP_NET_BIND_SERVICE` only), installed to `/usr/lib/systemd/system/`, never enabled by the package |
| `server/hub.conf.example` | Commented `SNOOPY_HUB_*` settings; packaged to `/usr/share/doc/snoopy/` and at the tarball root; every flag must appear in it (tested) |
| `server/cmd/snoopy-camera/` | Camera CLI (`realMain`, `-version`) and the administrator's commands `fetch-model`, `import-model` and `activity-test`; exit 0 on signal/-help/-version, 1 runtime error, 2 usage/config error |
| `server/internal/camera/` | Camera config (`SNOOPY_CAMERA_*`, `ParseConfig`), `source` (frame socket, newest picture per uid), `director` (what is shown: screen, slate or dashboard; motion), `webAPI` (the picture for snoopy-hub: `/sse/image`, `/images/`), `advertise` (Avahi: `_snoopy._tcp` for the hub, `_rtsp._tcp` for VLC; what to announce is the pure `services`), `store` (saved video), `metrics`/`dashboard` (the idle picture), picture fitting and stamping, supervised H.264 encoder, RTSP server, `Run` |
| `server/internal/camera/activity` | Activity classification: `Sampler`, preprocessing, the decision, `Prompts`, `model.json` (all without cgo), and `open_onnx.go` (build tag `onnx`, cgo) with its stub `open_stub.go`; `Fallback` (remote, then local, with a circuit breaker). Wired up in `camera/classify.go` |
| `server/internal/camera/activity/remote` | The remote classifier: one Anthropic Messages request for each picture, through the official Go SDK (pure Go); its prompt; `remotetest`, a fake server for tests |
| `server/internal/camera/activity/modeldir` | Makes a model directory: `Import` (from files), `Fetch` (downloads the pinned files of `TinyCLIP`, then the same), `Check`; with `onnxfile` (reads ONNX files and cuts an encoder out), `bpe` (CLIP's tokenizer) and `activitytest` (small models for tests). Commands in `cmd/snoopy-camera/model.go` |
| `server/internal/archive` | What was saved, by time: the `Archive` interface, its HTTP API (`Handler`), its MCP server (`MCP`, with the official Go SDK), signed addresses for a video (`Links`), the client for a camera (`Client`) and the MCP server for several (`MCP.Cameras`, for the hub), limits and the parsing of times; `archivetest` for tests. `camera/archive.go` is the camera's |
| `server/internal/camera/clip` | The saved video's format and time: `Init` and `Reference` put the time of day into new files, `Library` lists what the files cover and cuts a span out of them on keyframes, without decoding |
| `server/internal/camera/stills` | The pictures that were classified: `Keeper` saves them (one goroutine, a short queue) and deletes old ones, `Library` finds them by time; `camera/pictures.go` wires it up |
| `server/internal/camera/exif` | A small writer of EXIF data |
| `server/internal/camera/frames` | Frame socket protocol and `Sender`, the recorder's side of it |
| `server/internal/camera/onvif` | ONVIF device, media and PullPoint event services, WS-UsernameToken and HTTP Digest sign-in, WS-Discovery |
| `server/internal/digest` | HTTP Digest shared by snoopy-camera (server) and snoopy-hub (`Transport`, client) |
| `server/snoopy-camera.service` | systemd **system** unit (`DynamicUser=yes`), installed to `/usr/lib/systemd/system/`, never enabled by the package; needs `/etc/snoopy/camera.conf` |
| `server/camera.conf.example` | Commented `SNOOPY_CAMERA_*` settings; packaged to `/usr/share/doc/snoopy/` and at the tarball root; every flag must appear in it (tested) |
| `systemtest/` | System tests of a running `snoopy-camera` (build tag `system`), a Go module of its own; `run-local.sh` starts the camera on loopback and runs them |
| `docs/camera.md` | Camera guide (adopting in UniFi Protect, settings, firewall, security, troubleshooting); packaged to `/usr/share/doc/snoopy/` |
| `docs/hub.md` | Hub guide (deployment, configuration table, TLS, firewall, security, API); packaged to `/usr/share/doc/snoopy/` |
| `docs/attestation.md` | Attestor threat model, checks, states, **normative heartbeat protocol**, runbook; packaged to `/usr/share/doc/snoopy/` |
| `docs/telemetry.md` | Every metric, span and log attribute, how to turn telemetry on, privacy; packaged to `/usr/share/doc/snoopy/` |
| `scripts/` | `fetch-onnxruntime.sh` (the library for the packages, pinned with checksums, into `build/`), `check-glibc.sh` (release build); nfpm post-install (prints how to enable; never enables) / pre-remove (global disable on erase) scripts |
| `.goreleaser.yaml` | Release build (`dir: server`, builds `snoopy`, `snoopy-attest`, `snoopy-hub` and `snoopy-camera`): tar.gz, rpm, deb; changelog disabled |
| `assets/` | Images, stored in Git LFS (CI checkouts use `lfs: true`) |
| `.github/workflows/` | `server.yml` (CI), `release.yml` (tag-driven release) |
| `renovate.json` | Renovate dependency updates (gomod, GitHub Actions) |

## Build and test

Server (run from `server/`):

```bash
gofmt -l .                 # must print nothing
go vet ./...
go build ./...             # all four binaries
go test -race -count=1 ./...
golangci-lint run          # v2 config in server/.golangci.yml, whole module
go run . -version
go run ./cmd/snoopy-attest -version
go run ./cmd/snoopy-hub -version
go run ./cmd/snoopy-camera -version
```

Running the recorder for real needs a GNOME Shell session on the D-Bus session
bus; tests must not depend on one.
`snoopy-attest check` needs root on a real desktop; tests never do.

Activity classification with ONNX Runtime (needs gcc; from `server/`):

```bash
../scripts/fetch-onnxruntime.sh amd64
export SNOOPY_TEST_ACTIVITY_LIBRARY=$PWD/../build/onnxruntime/amd64/libonnxruntime.so
go vet -tags onnx ./... && go test -race -tags onnx ./internal/camera/... ./cmd/snoopy-camera
golangci-lint run --build-tags onnx ./internal/camera/... ./cmd/snoopy-camera
# Sends the pictures in DIR/<activity>/ to the remote model at three sizes (about $0.03 for 100):
SNOOPY_TEST_ACTIVITY_IMAGES=DIR SNOOPY_TEST_ACTIVITY_REMOTE_KEY=... go test -run EvaluateRemote -timeout 1h -v ./internal/camera/activity/remote
# Synthetic pictures for that (needs Playwright; do not commit them):
node internal/camera/activity/remote/testdata/screens/render.js DIR
# With the files of the supported model (model.onnx, tokenizer.json):
SNOOPY_TEST_ACTIVITY_FILES=DIR go test -tags onnx -run SupportedModel -v ./internal/camera/activity/modeldir
# With a model directory, and pictures sorted into one directory per activity:
export SNOOPY_TEST_ACTIVITY_MODEL=DIR SNOOPY_TEST_ACTIVITY_IMAGES=DIR
go test -tags onnx -run Evaluate -bench Classify -v ./internal/camera/activity
```

System tests (run from `systemtest/`; need ffmpeg, not a desktop):

```bash
go vet -tags system ./...
./run-local.sh
```

Packages: `goreleaser check` and
`goreleaser release --snapshot --clean --skip=publish` from the repo root. Needs
gcc and, for arm64, `gcc-aarch64-linux-gnu` and `libc6-dev-arm64-cross`.

CI mirrors these commands; keep them passing locally before pushing.

## Conventions

- **The recorder owns no network ports; only host services do.** `snoopy` runs
  once for every logged-in user, so it must not listen on a port or socket,
  advertise anything, or use a path that users share: two people can be logged
  in, and whatever the second cannot have would end their recording
  (`TestTwoRecordersShareNothing`). What exists once per computer belongs to a
  system service (`snoopy-camera`), and the recorder is only ever its client.
  Nothing outside the session bus and the output directory may make it exit.
- **Removed settings** (`removedFlags` in `server/config.go`): a setting that
  goes away is ignored with one startup warning that names it, never its value,
  in managed and unmanaged mode, so that an upgraded desktop goes on recording
  with the configuration file it has. Keep the variables in that list for good;
  the flags may go after a release.
- **Conventional Commits** (`feat:`, `fix:`, `sec:`, `perf:`, `docs:`,
  `test:`, `ci:`, `chore:`). Release notes are generated by GitHub
  (`gh release create --generate-notes`), not by GoReleaser.
- **Docs follow code.** When you add or change a flag, env var, endpoint,
  mDNS TXT record, file location or package contents, update `README.md` in
  the same change (configuration table, API table, install steps).
- **Segment rotation** (`recordLoop` in `server/record.go`): GNOME
  Shell refuses a second screencast from the same D-Bus client, so the server
  holds two session-bus connections and starts the next segment on the idle
  one before stopping the current one (overlap, no gap). If that start is
  refused it falls back to stop, `-pause`, start on the same connection; while
  it is only slow, the current recording goes on. The loop is
  tested through the `screencaster` interface with fakes; keep it that way
  rather than requiring a live GNOME session.
- **One start request at a time**: every start goes through
  `recorder.begin`, which does nothing while `recorder.pending` is set. GNOME
  Shell carries out every `Screencast` call in turn even if the caller gave
  up, so never abandon one on a timeout: wait, and adopt the late recording.
  Never call `Stop` on a client with a pending start (GNOME forgets the
  recorder but keeps recording). Only closing the connection cancels a start:
  `Reconnect` after `screencastGiveUp`, or the process exiting. The reasons,
  from screencastService.js, are at `recorder.pending`. Starts that fail never
  end the process; log one line per spell (`recorder.failed`).
- **Session events** (`server/events.go`): locking makes GNOME Shell kill
  screencasts and refuse new ones until unlock (sources cited in
  `events.go`). The loop consumes `sessionEvents` (`evLocked`,
  `evUnlocked`, `evResumed`, `evScreencastError`): it never starts while
  locked (also at startup, via `GetActive`), and on unlock/resume starts a
  fresh segment at once (one retry after `recoverDelay`, then `startRetryMin`
  doubling to `startRetryMax`, as for any refused start). The D-Bus source matches signals by well-known sender so
  other session processes cannot fake a lock. Failing to subscribe is not
  fatal (log, carry on). Test new behaviour with `fakeEvents`, never a live
  session.
- **Stall detection**: `-stall-timeout` (default `5m`, `0` disables)
  restarts a segment whose file size and mtime have not changed for that
  long while unlocked, checked on the health-check tick, at most once per
  timeout. Output is damage driven (with a 1 s pipewire keepalive) and
  buffered, so do not make it aggressive. The file stat is injectable
  (`loopConfig.stat`).
- **Exit codes**: `realMain` returns 0 on SIGINT/SIGTERM, in a
  display-manager greeter session and for a user with only text sessions
  (see below), 1 on errors
  (including D-Bus loss, after stopping the screencast) and 2 on invalid flags or `SNOOPY_*`
  values. Do not call
  `os.Exit` or `log.Fatal` inside `run`; it would skip the cleanup.
  `Restart=on-failure` in the user unit relies on the status-1 exit, so
  anything that must not restart (greeter, text-only, lockdown) is never
  status 1. A failed or slow screencast start never exits. The unit has no
  start limit: hitting it would end recording until a manual start.
- **Login screens** (issue #16), three layers; keep all of them:
  1. The unit has `ConditionGroup=!gdm`: GDM's greeter users (dynamic
     `gdm-greeter*` users on newer GDM, UIDs outside the system range, so
     `ConditionUser=!@system` does not match) share the `gdm` group. A
     failed condition is a clean skip, not a failure. Other display managers
     are a drop-in for the administrator (documented in README).
  2. `realMain` asks logind (system bus, `ListSessions` filtered by our uid;
     a user-manager service is not in a session scope, so never
     `GetSessionByPID`) before recording starts. If the
     uid has at least one session other than `manager*`/`background*`/`none`
     and all of those are class `greeter`, it logs one line and returns 0.
     The decision is the pure `greeterOnly` over `userSessionSource`, tested
     with fakes. Any logind error or no sessions means run normally (one log
     line at most). Only `greeter` triggers the skip, not `lock-screen` or
     the `user*` classes. The same query also skips a uid whose interactive sessions are
     all logind type `tty` (console/SSH; issue #22): the unit is
     `WantedBy=graphical-session.target`, but an explicit `systemctl --user
     start` would otherwise fail activating `org.gnome.Shell.Screencast`
     and restart forever. Only `tty` counts as text; `unspecified` or an
     empty type runs (`textOnly`, `skipReason`).
  3. GNOME Shell's `Saving to disk is disabled` refusal
     (`org.gnome.Shell.Screencast.Error.SaveToDiskDisabled`, matched by
     `isSaveToDiskDisabled`; sources cited in `record.go`) is a waiting
     state, never fatal: at startup or on any later start the loop logs once,
     retries quietly every `lockdownRetryDelay` (unexported constant, no
     flag; `loopConfig.lockdownRetry` only for tests) and logs again when
     recording starts.
- **systemd unit**: `WantedBy=graphical-session.target` with `PartOf=` and
  `After=` on the same target, so it only runs in graphical sessions. Do not
  switch back to `default.target` (SSH/TTY logins would restart-loop).
  `ExecStart=/usr/bin/snoopy` takes no arguments; configuration comes from
  the `EnvironmentFile=` lines.
- **No auto-enable**: package scripts must not enable the unit (enabling
  screen recording is the administrator's choice). `postinstall.sh` only
  prints instructions; `preremove.sh` still runs `systemctl --global disable`
  on real removal (guarded by `$1` and `|| true`).
- **Env fallbacks**: every flag's default comes from `SNOOPY_<FLAG>` (flag
  name upper-cased, `-` to `_`) via `envDefaults`, so `-help` shows the
  effective default. Precedence: flag > env > built-in. Invalid env values
  exit 2. A new flag needs its env default (in `resolveConfig`), a line in
  `server/snoopy.conf.example` and a row in the README configuration table.
- **Managed mode**: if `/etc/snoopy/snoopy.conf` (path is the unexported
  `managedConfigPath`, never a flag or env var) sets `SNOOPY_MANAGED` true
  and is root-owned and not group/world-writable, that file plus built-in
  defaults are the only source: env and flags are ignored (names logged).
  Precedence is "managed file > nothing else". Wrong ownership or mode logs
  a warning and runs unmanaged; invalid values exit 2. The decision lives in
  the pure `resolveConfig` (unit-tested with synthetic uid/mode); the file is
  parsed with `snoopy/internal/envfile` from the opened descriptor. Keep both
  `EnvironmentFile=` lines in the unit.
- **Live view** (`server/follow.go`): the record loop names the file to
  follow (`loopConfig.onRecording`, `currentRecording`). Its only consumer is
  snoopy-camera: with `SNOOPY_CAMERA_SOCKET=none` nothing is decoded. Never look for the
  newest file in the directory: it may be from an earlier login and would be
  shown and saved as live. The recording is WebM or MP4 depending
  on GNOME's pipeline, so test both. GNOME may delete a segment and create it
  again under the same name: identity is `os.SameFile`, never the path. Its
  MP4 (GStreamer `first-moov-then-finalise`) has each fragment's index
  *after* the data, and size 0 in the header of the `mdat` being written.
  ffmpeg cannot follow that, neither through a pipe (it needs to seek back)
  nor from the path with `-follow 1` (it takes size 0 as "to the end"), so
  `tailMP4` passes on complete boxes only and moves each index first; the
  layout and sources are described in `mp4tail.go`. Keep ffmpeg's arguments
  (`decoderArgs`) valid from 6.1 to 9.x; `-enc_time_base` must stay numeric and
  finer than the frame distance, or ffmpeg's guessed frame rate makes
  timestamps collide. `findMP4Keyframe` lets a decoder that keeps failing at
  one frame resume later in the file (MP4 only). Tests build that layout
  from ffmpeg's output, and use the real muxer where GStreamer is installed.
- **Stale picture** (`server/stale.go`): `staleMonitor` logs once per spell
  and once on recovery; clock, stat, frame and lock state are injected. The
  lock state comes from the record loop (`loopConfig.onLocked`).
- **Camera (`snoopy-camera`)**: a system service, so that the camera exists
  from boot and its password is out of the user's reach. The recorder only
  offers pictures (`frames.Sender`; without the service it retries, with one
  log line per spell), and
  must never be held up or stopped by it. Who is shown is decided by logind's
  active session on `seat0` and the sender's `SO_PEERCRED` uid, never by what
  a sender says. The picture size, frame rate, H.264 parameters, UUID and
  profile tokens are fixed for the life of the service: video recorders store
  them at adoption, so changing how any of them is derived is a breaking
  change. Requests to reconfigure it get `ter:ConfigModify`. When there is no
  screen to show it shows a slate saying why, never a stale picture. Test the
  `director` with fake sessions and the ONVIF services through `httptest`;
  the test with a real ffmpeg skips without it.
- **Saved video and frames** (`internal/camera/clip`, `stills`): the user they
  show must not be able to open or delete them (directories 0700, files 0600).
  A time in a file is UTC; only the names of videos are local time, which the
  reader resolves with the file's own time (test with a change of the clocks).
  Files from older versions have to stay readable. Nothing waits for the disk:
  what does not fit into a queue is dropped and counted.
- **The archive** (`internal/archive`, `camera/archive.go`): 30 days of a
  person's screen. It does not exist without its own token, which opens nothing
  else, and the camera's password does not open it (tested for every route). It only
  reads. No part of a path comes from a client: files are found by time, and opened
  through `os.Root`. Everything has a limit: spans, lists, videos at a time,
  classifications a minute, time to download. Each question is logged, without the
  answer; whose screen and from where only in `telemetry.LocalText`. Where a
  cut ends early, say so (`Next`), never leave out something silently.
  MCP tools are read-only, stateless, and go through the same `Archive` as HTTP, so
  that limits and the log hold for both. `/mcp` takes only a bearer token: HTTP
  Digest would not protect the question in the body.
  The hub (`internal/hub/archives.go`) keeps nothing and has one token for clients
  and one for each camera, which clients never see; what a camera answers is checked
  like anything from the network. A camera that is off is `offline`, not an error.
- **Activity classification** (`internal/camera/activity`): optional, and
  nothing else may depend on it or suffer from it.
  - cgo only in files with the `onnx` build tag, and only the released
    `snoopy-camera` is built with it. Everything else, and every test without
    the tag, has to work with `CGO_ENABLED=0`.
  - Never commit a model or a shared library. The supported model is TinyCLIP
    (MIT). Never ship, download or recommend one whose licence restricts its
    use; `import-model` is for whoever has the right to another one.
  - Who classifies (`off`, `local`, `remote`) is the administrator's decision.
    Never go to `remote`, recommend it in a log line or make it a default: it
    sends pictures of the whole screen away.
  - Only `fetch-model` downloads, and only files whose SHA-256 is in the code.
    `import-model` never uses the network (tested), and the service only for
    the remote classifier.
  - The remote classifier works without cgo, through Anthropic's official SDK;
    no HTTP by hand, and no environment variables of the SDK's. One attempt for
    each sample, no retries within it, no redirects. Any failure means the local
    model, whose answer is provisional: on a screen that stays the same,
    `Fallback` asks again at a later sample.
    Look things up in the API's documentation before changing the request: what
    a model does not support is a 400, which looks like a fallback.
  - Its key is only an environment variable, never in a flag, `-help`, a log, an
    error or a span. What the server says in an error can repeat it, so that
    only goes to whoever runs `activity-test --remote`.
  - Test with `remotetest`; no test may need a key or the internet.
  - An administrator needs nothing but the packages: no Python, Go or gcc.
  - What `import-model` cannot be sure of is an error or a note, never a guess:
    a wrong tokenizer, padding or preprocessing only shows as bad results.
  - ONNX Runtime stays at 1.28.0, and `onnxruntime_go` below v1.33: later
    official builds send telemetry to Microsoft by default.
  - It reads the picture that the director has decoded anyway; do not decode
    another. One thread, no spinning, no queue, no allocation for each picture.
  - Never log a result or a score, keep them out of spans, and never save one:
    the pictures that were classified are kept (`stills`), and can be classified
    again. Encoding them for the disk happens in `stills`' goroutine; the
    sampler never waits for it. A picture is kept once, also if it has two
    activities.
  - Each picture adds exactly 1 to `snoopy.camera.activity.classifications`, in
    shares if it has two activities (`Result.Second`; two at most, and only from
    the remote model).
  - The remote model's descriptions (`remote/prompt.go`) are not the local
    one's `Prompts`, so they can change without the next point. Keep the table in
    `docs/camera.md` in line with them, and the prompt short: each picture pays
    for it. The model answers without thinking and goes by the look of things,
    so let it write down what it sees in a field of its own, before the
    activities (the order of the schema counts), and enforce the rest in
    `answer.result`. Try a change with the real model before a release;
    `remote/testdata/screens/render.js` makes synthetic pictures for that, which
    prove less than real screenshots.
  - Changing `Prompts` or `Activities` makes every administrator run
    `fetch-model` or `import-model` again: `LoadModel` refuses a directory made
    with others (`PromptsSHA256`, pinned by `TestInstalledModelsStayValid`). Mention it in the release. Choose prompts and
    limits with one set of pictures and judge them with another.
- **System tests** (`systemtest/`) live in their own module, so that the
  client library stays out of `server/go.mod`. They talk to the camera with
  an independent ONVIF library, never with our own code or hand-written SOAP,
  and skip unless the environment names a camera. Never commit a real host
  name, address, user name or password.
- **Version**: injected at link time (`-X main.version=...`, plus `commit`
  and `date`); `snoopy -version` prints it, and `snoopy-camera` advertises the
  same value in the mDNS TXT record `ver=`. Clients must treat `ver` as informational
  and not compare it to a fixed value. A `snoopy-camera` built from a checkout
  without it says `dev-<revision>[-dirty]` (pure `versionFrom`); ONVIF reports
  the same value as `FirmwareVersion`, with the fixed
  manufacturer `Snoopy` and model `Camera`.
- **Attestor (`snoopy-attest`)**: the checks are pure functions over
  injectable `procfs.FS`, a logind `SessionSource` and a clock
  (`attest.Checker`); test them with fake `/proc` trees from
  `procfs/procfstest` and fake sessions, never requiring root, a system bus
  or a GNOME session. `TrustedUID` stands in for root in tests.
- **Heartbeat protocol**: `docs/attestation.md` is normative for heartbeat
  v1 (fields, pin format, responses, timing, reasons). Any change to
  `server/internal/attest/heartbeat` (or to the reason list in
  `internal/attest/checks.go`) must update that document in the same commit.
- **Attestor unit**: the package installs `snoopy-attest.service` but never
  enables it; `postinstall.sh` may only `daemon-reload` and `try-restart`
  (restart if already running), `preremove.sh` disables it on real removal.
  Do not add logic that restarts users' recorders after an upgrade.
- **Managed-mode agreement**: the recorder decides managed mode in
  `server/config.go` (`parseManagedSwitch`, `resolveConfig`: root-owned,
  regular file, not group/world-writable, `1`/`true`/`yes`); the attestor
  re-checks the same file in `server/internal/attest/checks.go`
  (`managedSwitchOn`, `checkRecorder`), along with the default output dir
  (`~/.cache/snoopy/video`), video extensions (`.webm`/`.mp4`) and unit name (`snoopy.service`). Keep them in
  agreement; `TestParseManagedSwitchTable` and
  `TestManagedSwitchOnAgreesWithRecorder` pin the same truth table.
- **Hub (`snoopy-hub`)**: discovery sits behind `discovery.Browser` (the
  Avahi code behind `avahiBus`); test with fake browsers/buses and the
  `hubtest` fake desktop, never a real Avahi or system bus. Avahi being
  unavailable is never fatal: `Supervise` logs, emits `Reset` and retries,
  static entries keep working. Browse subscribes to the ServiceBrowser
  signals before `ServiceBrowserNew` so no early `ItemNew` is lost.
- **Hub proxy**: the hub only connects to `Service.DialAddr()` of a registry
  entry looked up by id, in a URL always through `Service.URL`, which escapes
  an IPv6 zone; never build an upstream URL from request data other
  than a name that passed `ValidImageName`. The desktop client must not
  follow redirects (`registry.NewHTTPClient`). Keep one upstream SSE
  connection per online desktop (`upstream.Manager`), fanned out to
  browsers; the UI uses the single `/api/events` stream.
- **Untrusted network strings**: instance names, host names and TXT values
  come from anyone on the LAN. Escape them (html/template, encoding/json,
  `textContent` in `hub.js`, never `innerHTML`), never use them in ids
  unslugged (`registry.ID`), and only put validated host names
  (`registry.ValidHost`) into `rtsp://` URLs.
- **Hub UI**: embedded vanilla HTML/CSS/JS in `internal/hub/web/ui` (not a
  directory named `assets`: `**/assets/**` is stored in Git LFS), no build step, no external assets or CDNs, nothing inline (the CSP allows
  only `'self'`). Keep it keyboard operable, readable in light and dark, and
  usable at phone widths.
- **Hub flags** follow the env-fallback convention with the `SNOOPY_HUB_`
  prefix; a new flag needs a line in `server/hub.conf.example` and a row in
  the `docs/hub.md` table. The password is applied after parsing so `-help`
  never shows it, and it must never be logged. The hub unit is never enabled
  by the package (`postinstall.sh` only `try-restart`s it).
- **Telemetry**: all components log through `log/slog` and emit OpenTelemetry
  metrics through `internal/telemetry`; never use package `log` or
  `fmt.Fprint` for the log once a component runs. Pass the component's
  `instruments` (or a `*slog.Logger`) down; there are no globals.
  - New behaviour gets a metric, in the component's `instruments.go` and in
    `docs/telemetry.md` (tested). Attributes have few, fixed values: never a
    file, a frame, a user, a desktop or anything a client sent.
  - Logs go to OpenTelemetry when it is configured; stderr (the journal) is the
    fallback. Nothing is logged to both, except for what an operator must find
    with `journalctl`: mark the error that ends a component, and warnings about
    its configuration, with `telemetry.AlsoLocal`. `reporter` in `export.go`
    holds each line until its export is confirmed and writes it to stderr if it
    is not. Never print to stderr past it once `telemetry.Setup` has run.
    Subcommands for a person (`snoopy-attest check`) print as they like.
  - The message is all that the journal shows, so it has to make sense without
    the attributes. Operators grep them: keep the text of existing ones.
  - Nothing sensitive leaves the computer: no pictures, window titles, paths,
    credentials or addresses. `scrub` removes paths and addresses from texts,
    and an allow list (`filter.go`) limits span and HTTP attributes, but that
    is the safety net: give the collector the plain message and put such
    details in `telemetry.LocalText`.
  - Spans only where there is a request, never for a frame, a probe or a
    stream that stays open.
  - It never blocks, fails or ends a component. Export problems are logged
    locally, once per spell, and never through the telemetry log (but for the
    one line when logs are delivered again).
  - In managed mode the recorder takes `OTEL_*` from the managed file only
    (`managedTelemetryEnv`). The SDK reads the process's environment, so that
    is replaced before `Setup`; keep that order.
- Dependencies are updated by Renovate; do not add Dependabot config.

## Releasing

A single `vX.Y.Z` tag releases the whole monorepo:

1. `gh release create vX.Y.Z --target main --generate-notes` creates the
   tag and the GitHub release (notes generated by GitHub) and triggers
   `release.yml`.
2. GoReleaser appends the server artifacts and install instructions to that
   release (`release.mode: append`); its own changelog is disabled so the
   notes are not duplicated.

Pre-1.0, minor versions may change flags and endpoints; call this out in the
commit message (`feat!:` / `BREAKING CHANGE:`).
