# Telemetry: metrics, logs and traces

Every snoopy component can send metrics, logs and traces to an OpenTelemetry
collector, such as Grafana Alloy. This is **off by default**: until you name a
collector, nothing is collected or sent, and the components log to the journal
exactly as before. Once you do, **logs go to the collector instead of the
journal**; see [Where the logs are](#where-the-logs-are).

Telemetry never gets in the way of a component. Everything is sent in the
background from queues of a fixed size; metrics and traces that do not fit are
dropped. While the collector is away, the log lines are in the journal. It
delays an exit by at most 3 seconds.

## Turn it on

The components use OpenTelemetry's
[standard environment variables](https://opentelemetry.io/docs/specs/otel/configuration/sdk-environment-variables/).
One is enough:

```bash
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318
```

Put it in the configuration file of each component that should send telemetry,
and restart that component:

| Component | `service.name` | File | Restart |
| --- | --- | --- | --- |
| Recorder | `snoopy-recorder` | `/etc/snoopy/snoopy.conf` (or the user's `~/.config/snoopy/snoopy.conf`) | at the next login, or `systemctl --user restart snoopy.service` |
| Camera | `snoopy-camera` | `/etc/snoopy/camera.conf` | `systemctl restart snoopy-camera.service` |
| Hub | `snoopy-hub` | `/etc/snoopy/hub.conf` | `systemctl restart snoopy-hub.service` |
| Attestor | `snoopy-attest` | `/etc/snoopy/attest.conf` | `systemctl restart snoopy-attest.service` |

`snoopy-attest check`, `pin` and `keygen` never send anything.

| Variable | Meaning |
| --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | The collector's OTLP/HTTP address; each signal goes to `/v1/metrics`, `/v1/logs` or `/v1/traces` there |
| `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, `..._LOGS_ENDPOINT`, `..._TRACES_ENDPOINT` | The whole URL for one signal. If only these are set, only those signals are sent |
| `OTEL_METRICS_EXPORTER`, `OTEL_LOGS_EXPORTER`, `OTEL_TRACES_EXPORTER` | `none` switches one signal off |
| `OTEL_SDK_DISABLED` | `true` switches everything off |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | Only `http/protobuf`, the default. With `grpc` (port 4317) nothing is sent, and a warning says so |
| `OTEL_EXPORTER_OTLP_HEADERS` | Extra headers, for example for a sign-in |
| `OTEL_EXPORTER_OTLP_CERTIFICATE`, `..._TIMEOUT`, `..._COMPRESSION` | As in the specification |
| `OTEL_RESOURCE_ATTRIBUTES` | More attributes for everything, for example `deployment.environment.name=home` |
| `OTEL_METRIC_EXPORT_INTERVAL` | Milliseconds between metric exports (60000) |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | Which traces are kept: all (`parentbased_always_on`), as there are few |

Invalid telemetry settings are warned about in the journal and ignored; they
never stop a component.

## Where the logs are

| | Collector | Journal (stderr) |
| --- | --- | --- |
| No endpoint for logs, `OTEL_LOGS_EXPORTER=none` or `OTEL_SDK_DISABLED=true` | nothing | everything |
| Logs are exported | everything | start-up and failures only |
| Logs are exported, but the collector is away | what still reaches it | everything, until it is back |

While logs are exported, the journal has only:

- what happens before telemetry starts, such as errors in the configuration,
  and the recorder's warnings about its settings (managed mode, settings that
  no longer exist). The warnings go to the collector too;
- one line at startup that says where the logs are:
  `Telemetry enabled: sending metrics, logs, traces to the OpenTelemetry
  collector; logs are exported over OTLP to 127.0.0.1:4318; the journal shows
  only start-up and failures`;
- the error that ends a component. It goes to the collector too;
- problems with telemetry itself, one line each time they begin and end.

So with telemetry on, troubleshooting starts in the log backend, not with
`journalctl`. In Loki, for example, by `service.name`:

```logql
{service_name=~"(.*/)?snoopy-camera"}
```

The optional part before the name is there because Alloy's
`otelcol.exporter.loki` also puts the namespace in front of it.

**When the collector is away.** A component keeps each line until the collector
has confirmed it. If an export fails, gets no answer for 5 seconds, or more
lines wait than the queue holds (2048), it writes `telemetry cannot be
delivered (logs)` with the reason, the lines that were waiting, and from then
on every line at once. The first export that succeeds ends this, with
`Logs are delivered to the collector again` in both places. As an export needs
something to send, a quiet component notices with its next line. What the
collector had not confirmed when a component ends is written to the journal as
well.

Lines that were waiting are therefore in the journal a few seconds late, with
the time at which they were written there. Some lines may be in both places:
the queue is sent once the collector is back.

### Supervised desktops

The recorder runs as the user it records. In
[managed mode](https://github.com/goodtune/snoopy#managed-mode) its telemetry
settings come only from `/etc/snoopy/snoopy.conf`, like everything else: every
`OTEL_*` variable in the user's environment is ignored (and named in the log),
and so are the variables that would send telemetry through a proxy or trust
another certificate (`HTTPS_PROXY`, `SSL_CERT_FILE` and the like). If the file
has no `OTEL_*` settings, the recorder sends nothing.

`/etc/snoopy/snoopy.conf` has to be readable by every user, so do not put a
token into `OTEL_EXPORTER_OTLP_HEADERS` there. Send to a collector on the same
computer, and let that one sign in to wherever the data goes.

A user can still send made-up data to a collector that listens on the same
computer. Whether the recorder is genuine is for
[snoopy-attest](attestation.md) to say, not for telemetry.

### Grafana Alloy

Run Alloy on each computer and let it pass everything on. The names
`default` and `tempo` stand for what your configuration already has:

```alloy
otelcol.receiver.otlp "snoopy" {
  http {
    endpoint = "127.0.0.1:4318"
  }
  output {
    metrics = [otelcol.exporter.prometheus.snoopy.input]
    logs    = [otelcol.exporter.loki.snoopy.input]
    traces  = [otelcol.exporter.otlphttp.tempo.input]
  }
}

otelcol.exporter.prometheus "snoopy" {
  forward_to = [prometheus.remote_write.default.receiver]
}

otelcol.exporter.loki "snoopy" {
  forward_to = [loki.write.default.receiver]
}
```

Alloy may go on collecting the journal of the snoopy units: there is next to
nothing in it twice, and it has what the components could not deliver.

With the OpenTelemetry Collector, this prints what arrives:

```yaml
receivers:
  otlp:
    protocols:
      http:
        endpoint: 127.0.0.1:4318
exporters:
  debug:
    verbosity: detailed
service:
  pipelines:
    metrics: {receivers: [otlp], exporters: [debug]}
    logs: {receivers: [otlp], exporters: [debug]}
    traces: {receivers: [otlp], exporters: [debug]}
```

Backends may change metric names: Prometheus usually gets
`snoopy_recorder_frame_age_seconds` for `snoopy.recorder.frame.age`.

## What is sent

Everything carries these resource attributes:

| Attribute | Value |
| --- | --- |
| `service.name`, `service.namespace`, `service.version` | `snoopy-<component>`, `snoopy`, the component's version |
| `host.name` | The computer |
| `service.instance.id` | The host name; for the recorder, of which there is one per user, host name and uid |
| `user`, `uid` | Recorder: whose session is recorded. Attestor: the supervised user |
| `device_id` | Attestor: `SNOOPY_ATTEST_DEVICE_ID` |

### Metrics

#### Recorder

| Metric | Type, unit | Attributes | Meaning |
| --- | --- | --- | --- |
| `snoopy.recorder.recording` | gauge | | 1 while the session is being recorded |
| `snoopy.recorder.session.locked` | gauge | | 1 while the session is locked (nothing is recorded then) |
| `snoopy.recorder.start.pending` | gauge | | 1 while GNOME Shell has not answered a request to start a recording |
| `snoopy.recorder.segment.starts` | counter, `{start}` | `result`: `ok`, `refused`, `lockdown` (saving to disk is disabled), `timeout` (never answered) | Requests to start a recording, each counted once, when it is over |
| `snoopy.recorder.segment.start.duration` | histogram, s | `result` | How long GNOME Shell took to answer |
| `snoopy.recorder.stall.restarts` | counter, `{restart}` | | Segments started because the last one's file stopped growing |
| `snoopy.recorder.frames.decoded` | counter, `{frame}` | | Pictures decoded for snoopy-camera |
| `snoopy.recorder.frame.age` | gauge, s | | Time since the last one; also grows while the session is locked |
| `snoopy.recorder.stale` | gauge | | 1 while the recording grows but no new picture is decoded |
| `snoopy.recorder.decoder.restarts` | counter, `{restart}` | `reason`: `replaced` (GNOME wrote the file again), `failed` | Restarts of the decoder within one recording |
| `snoopy.recorder.camera.connected` | gauge | | 1 while pictures are sent to snoopy-camera |

Without `snoopy-camera` (`SNOOPY_CAMERA_SOCKET=none`, or no ffmpeg) nothing is
decoded, and the last five are absent.

#### Camera

| Metric | Type, unit | Attributes | Meaning |
| --- | --- | --- | --- |
| `snoopy.camera.sources` | gauge, `{recorder}` | | Recorders that are connected |
| `snoopy.camera.frames.received` | counter, `{frame}` | | Pictures received from them |
| `snoopy.camera.state` | gauge | `state`: `live`, `locked`, `no_session`, `waiting`, `no_picture`, `unknown` | 1 for what the camera shows, 0 for the others |
| `snoopy.camera.rtsp.readers` | gauge, `{reader}` | | RTSP clients that are watching |
| `snoopy.camera.onvif.requests` | counter, `{request}` | `service`: `device`, `media`, `events`, `other`; `result`: `ok`, `fault`, `unauthorized` | ONVIF requests. Clients often try without a sign-in first, which is `unauthorized` too |
| `snoopy.camera.auth.failures` | counter, `{attempt}` | `service`: `onvif`, `rtsp`, `http`, `archive` | Sign-ins that were wrong |
| `snoopy.camera.motion.events` | counter, `{event}` | | Times that motion started |
| `snoopy.camera.encoder.restarts` | counter, `{restart}` | | Times that ffmpeg ended and was started again |
| `snoopy.camera.video.bytes` | counter, By | | Video written to the disk |
| `snoopy.camera.video.frames.dropped` | counter, `{frame}` | | Frames not saved because the disk was too slow |
| `snoopy.camera.archive.frames.saved` | counter, `{frame}` | | [Pictures of the screen](camera.md#saved-frames) that were classified and written to the disk |
| `snoopy.camera.archive.frames.bytes` | counter, By | | Their size |
| `snoopy.camera.archive.frames.dropped` | counter, `{frame}` | `reason`: `slow` (the disk does not keep up), `full` (the disk is nearly full and there is nothing older to delete), `error` | Classified pictures that were not saved |
| `snoopy.camera.archive.frames.deleted` | counter, `{frame}` | `reason`: `age`, `space` (the disk is nearly full) | Saved pictures that were deleted |
| `snoopy.camera.archive.requests` | counter, `{request}` | `operation`: `segments`, `frames`, `frame`, `classify`, `clip_info`, `video`; `via`: `http`, `mcp`, `link` (the address of a video that an MCP tool gave out); `result`: `ok`, `not_found`, `invalid`, `refused` (a limit, or turned off), `error` | Questions to the [archive](camera.md#the-archive) from someone who had its token. Who asked and for which time is in the log |
| `snoopy.camera.activity.classifications` | counter, `{classification}` | `activity`: `gaming`, `terminal`, `web_browsing`, `software_development`, `office_productivity`, `video_playback`, `messaging`, `desktop`, `unknown`; `source`: `local`, `remote` (where the model runs) | Completed [classifications](camera.md#activity-classification) of the screen, one every five seconds while it is live; in Prometheus `snoopy_camera_activity_classifications_total`. Every such sample counts, also one that repeats the last answer because the screen did not change. A picture adds 1 in total: 1 for its activity, or 0.5 for each of two that [share the screen](camera.md#activity-classification) (only from `remote`), so the value can be a fraction. The number of samples can be higher than `snoopy.camera.activity.remote.requests` with `result` = `ok` |
| `snoopy.camera.activity.inference.duration` | histogram, s | `source`: `local`, `remote` | How long the model took for each answer; for a remote one, the whole request |
| `snoopy.camera.activity.skipped` | counter, `{sample}` | `reason`: `not_live` (locked, or no picture), `unchanged` (counted again), `busy` (the last one is not finished), `error` (also without a local model while the remote one fails) | Times that there was no new answer |
| `snoopy.camera.activity.remote.requests` | counter, `{request}` | `result`: `ok`, `error`, `timeout`, `refused`, `rate_limited`, `invalid` (not one or two of the activities, or cut short), `breaker_open` (not sent, because the last ones failed; counted once for each new picture, not again while the screen stays the same) | Pictures for the [remote model](camera.md#use-a-remote-model). After a failure, the same picture [can be sent again](camera.md#when-it-fails) |
| `snoopy.camera.activity.remote.tokens` | counter, `{token}` | `type`: `input`, `output` | Tokens that the remote model reported, and charges for |
| `snoopy.camera.activity.fallbacks` | counter, `{classification}` | | Times that the local model was asked because the remote one had no answer. If the remote model fails again on a screen that stays the same, the last local answer counts on and this does not increase |
| `http.client.request.duration` | histogram, s | `http.request.method`, `http.response.status_code`, `error.type`, ... | Requests to the remote model |
| `http.server.request.duration` | histogram, s | `http.request.method`, `http.route`, `http.response.status_code`, ... | Requests over HTTP, without event streams. ONVIF's `PullMessages` waits for up to a minute by design |

The `snoopy.camera.activity` metrics are there only if classification is on. The
share of each activity in the last hour, in PromQL:
`sum by (activity) (increase(snoopy_camera_activity_classifications_total[1h])) * 5 / 60`
gives minutes, at the default interval. Half a picture for each of two activities
keeps such sums and shares right, but a panel or a query that expects whole
numbers, for example one that shows no decimals, can be off by one half. If there is no local model, the screen
counts as `unknown` from `remote` while the remote one fails. What the remote
model cost in the last day, in US dollars at the prices of Claude Haiku 5.5:
`sum(increase(snoopy_camera_activity_remote_tokens_total{type="input"}[1d])) * 0.1e-6 + sum(increase(snoopy_camera_activity_remote_tokens_total{type="output"}[1d])) * 0.5e-6`.

#### Hub

| Metric | Type, unit | Attributes | Meaning |
| --- | --- | --- | --- |
| `snoopy.hub.services` | gauge, `{desktop}` | `online`: `true`, `false` | Desktops the hub knows |
| `snoopy.hub.viewers` | gauge, `{stream}` | | Event streams that browsers have open (one per open page) |
| `snoopy.hub.upstream.reconnects` | counter, `{attempt}` | | Times a desktop's stream was requested again |
| `snoopy.hub.probe.failures` | counter, `{probe}` | | Health checks that failed |
| `snoopy.hub.archive.requests` | counter, `{request}` | `operation` and `result` as in `snoopy.camera.archive.requests`, and the result `offline`; `via`: `mcp`, `link` | Questions to the desktops' [archives](hub.md#the-past-of-all-screens-mcp), one for each desktop that is asked |
| `http.server.request.duration` | histogram, s | as above | Requests from browsers, without event streams and `/healthz` |
| `http.client.request.duration` | histogram, s | `http.request.method`, `http.response.status_code`, `error.type`, ... | Requests to desktops |

#### Attestor

| Metric | Type, unit | Attributes | Meaning |
| --- | --- | --- | --- |
| `snoopy.attest.state` | gauge | `state`: `recording`, `locked`, `no_session`, `degraded`, `absent` | 1 for the attested [state](attestation.md#states), 0 for the others |
| `snoopy.attest.check.failures` | counter, `{failure}` | `check`, `reason` (see [attestation.md](attestation.md#checks)) | Failed checks, counted in every evaluation |
| `snoopy.attest.evaluation.duration` | histogram, s | | Time to run all checks |
| `snoopy.attest.heartbeats` | counter, `{heartbeat}` | `result`: `ok`, `failed` (retried at once), `rejected` (device unknown), `error` | Heartbeats sent to KProxy |
| `http.client.request.duration` | histogram, s | as above | Requests to KProxy |

### Logs

Each log line is a record with a severity (`INFO`, `WARN` or `ERROR`) and,
where they apply, these attributes:

| Attribute | Value |
| --- | --- |
| `component` | `recorder`, `camera`, `hub` or `attest` |
| `user`, `uid` | Whose screen or recorder the line is about |
| `session`, `state` | Attestor: the logind session and the new state |
| `recording` | The recording's file name, without its directory |
| `desktop` | Hub: the desktop's name |

Lines written during a traced operation carry its trace ID. What is wrong with
a component's configuration file is reported before telemetry starts, so it is
only in the journal. See also [Where the logs are](#where-the-logs-are).

### Traces

| Span | Component | Meaning |
| --- | --- | --- |
| `snoopy.recorder.start` | recorder | One request to start a recording, until GNOME Shell answers. Attributes `snoopy.start.reason` (`first`, `segment`, `retry`, `fallback`, `unlocked`, `resumed`, `stalled`, `screencast_error`) and `snoopy.start.result`; events `timeout` (no answer for two minutes), `adopted` (answered after that), `retry` (with `snoopy.retry.delay`, in seconds), `canceled` |
| `snoopy.recorder.rotation` | recorder | The switch to the next recording, with its starts as children; event `fallback` if the old one had to be stopped first |
| `GET /...`, `POST /...` | hub, camera | One HTTP request, named by its route. ONVIF requests have `snoopy.onvif.service`, `snoopy.onvif.action` and `snoopy.onvif.result`; those to the archive `snoopy.archive.operation` and `snoopy.archive.result`; requests for a desktop have `snoopy.hub.desktop` |
| `GET` | hub | A request to a desktop, made for a browser's |
| `snoopy.hub.upstream.connect` | hub | Opening a desktop's event stream |
| `snoopy.attest.evaluate` | attestor | One run of all checks: `snoopy.attest.state`, `snoopy.attest.reasons` |
| `snoopy.attest.heartbeat` | attestor | One heartbeat: `snoopy.attest.state`, `snoopy.attest.heartbeat.result`. The request to KProxy, below it, carries a `traceparent` header |
| `snoopy.camera.activity.remote` | camera | One request to the [remote model](camera.md#use-a-remote-model), with `snoopy.activity.remote.result` as in the metric. It carries a `traceparent` header. Nothing about the picture or the answer |

A browser's request to the hub and the hub's request to the camera for it are
one trace. What repeats all the time has no spans: pictures of the live view
that the hub has in memory or fetches in advance, and health checks. An event
stream is a span that is over at once, with the event `snoopy.stream.opened`.

The pictures from the recorder to the camera are a continuous feed and not
traced. To look at both sides, filter by host and `uid`.

## Privacy

Never sent: pictures, window titles, passwords, tokens, the camera's user
name, the addresses of viewers and desktops, browsers' names, URLs, and
directories. Error messages of the system and of libraries often contain
paths and addresses, so each text is cleaned before it leaves: of a path only
the file name is left, and `<address>` or `<url>` replace the rest. Spans and
HTTP metrics keep only the attributes listed here. Lines in the journal have
the full text.

Sent, because it is the point: host names, desktops' names, login names and
uids, when someone's session starts, is locked and ends, and the names of
recordings (which contain their time, unless `-template` says otherwise).

If you turn on [activity classification](camera.md#activity-classification),
also what kind of thing the screen is used for (`gaming`, `messaging`...) and,
from that, when. The metric does not name the person, but the host name and
the recorder's metrics can. What a [remote model](camera.md#use-a-remote-model) is
sent, if you set one up, is not telemetry and goes only there: **pictures of the
whole screen**. The telemetry has the number of requests and tokens, and the log
names the host.

## Overhead

Off, telemetry costs nothing but disk space: each program is 10 to 16 MB
larger (the recorder went from 3 to 19 MB). On, each component sends a few
kilobytes of metrics a minute, its log lines within a second and its spans
within five. Each queue holds at most 2048 records.

## Troubleshooting

- **The journal is silent.** That is normal while logs are exported; see
  [Where the logs are](#where-the-logs-are).
- **Nothing arrives.** The component's journal says `Telemetry enabled: sending
  ...` at startup. If it does not, no endpoint is set where that component
  reads it (see the table above). Metrics follow after a minute.
- **`telemetry cannot be delivered`** in the journal names the reason. `connection refused`:
  nothing listens at that address. `404` or `unsupported protocol`: it is not
  an OTLP/HTTP port; 4317 is usually gRPC, 4318 HTTP.
- **The recorder sends nothing on a supervised desktop.** The settings have to
  be in `/etc/snoopy/snoopy.conf` itself.
- **Traces end at the hub.** The camera needs the endpoint in its own
  configuration too.
