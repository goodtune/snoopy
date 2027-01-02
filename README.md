<p align="center">
  <img src="assets/snoopy-500.jpg" width="300" alt="Snoopy logo" />
</p>

# Snoopy

Snoopy continuously records the screen of a GNOME desktop, and can show it live
to viewers and video recorders on your network.

It has four parts, all in one package:

- **Recorder** (`snoopy`, one per logged-in user): a user-session service that
  records the screen in overlapping segments through GNOME Shell's screencast
  D-Bus API. It opens no network ports.
- **Camera** (`snoopy-camera`, optional, one per computer): a system service
  that gets the live picture from the recorders and shows it on the network,
  after a sign-in, as an ONVIF network camera: to a video recorder such as
  UniFi Protect, to players such as VLC and to the hub
  ([snoopy-camera](#watch-the-screen-snoopy-camera)). It can also count what the
  screen is used for, with a model on the computer or, only if you choose that,
  a remote one.
- **Hub** (`snoopy-hub`, optional, one per network): a web app on the usual
  HTTPS port that lists every desktop running `snoopy-camera` and shows their
  screens, one at a time or several together
  ([snoopy-hub](#web-index-of-all-screens-snoopy-hub)).
- **Attestor** (`snoopy-attest`, optional): a root service for supervised
  desktops that vouches that the screen is being recorded
  ([snoopy-attest](#supervised-desktops-snoopy-attest)).

Typical uses: activity logs, monitoring a kiosk or unattended machine, or
capturing long-running screen activity without manual effort.

## Security

> [!WARNING]
> Recordings on disk are as sensitive as your screen, and so is the live
> picture.

- The recorder listens on no port. Recordings stay in the user's own
  directory, and the live picture goes only to `snoopy-camera` on the same
  computer, over a local socket.
- `snoopy-camera` is not enabled by the package, and does not start without a
  user name and password. Everything that shows the picture requires them
  (digest sign-in: the password does not cross the network). The video itself
  is not encrypted, so open its ports only to the viewers that need them
  ([firewall](docs/camera.md#firewall)).
- With `SNOOPY_CAMERA_ACTIVITY=remote`, and only then, `snoopy-camera` sends
  pictures of the whole screen to the model that you configure
  ([privacy](docs/camera.md#use-a-remote-model)).
- `snoopy-camera` keeps 30 days of video, and of single frames if it classifies
  them. They can be fetched over the network, by time, only if you set a separate
  token for that, which can then look back at all of it
  ([the archive](docs/camera.md#the-archive)).
- `snoopy-hub` shows the screens of many desktops to whoever can open it: give
  it a password too ([security](docs/hub.md#security-and-privacy)).

## Requirements

- Linux with a GNOME Shell session (Wayland or X11) that exposes
  `org.gnome.Shell.Screencast` on the session bus.
- systemd (the recorder runs as a systemd **user** service).
- `ffmpeg`, only for the live picture: the recorder decodes its recording with
  it for `snoopy-camera`, which needs it too. Without it recording still works.
  Install with `sudo dnf install ffmpeg` or `sudo apt install ffmpeg`.
- Avahi daemon, optional: `snoopy-camera` uses it to announce itself to
  `snoopy-hub` and VLC.

## Install

Download the package for your architecture from the
[GitHub releases](https://github.com/goodtune/snoopy/releases). Examples for
`v0.1.0` on x86_64 (on 64-bit ARM use `aarch64` in the rpm name and `arm64`
in the deb and tarball names):

```bash
# Fedora / RHEL
sudo dnf install https://github.com/goodtune/snoopy/releases/download/v0.1.0/snoopy-0.1.0-1.x86_64.rpm

# Debian / Ubuntu
wget https://github.com/goodtune/snoopy/releases/download/v0.1.0/snoopy_0.1.0_amd64.deb
sudo apt install ./snoopy_0.1.0_amd64.deb
```

**Another package named `snoopy`.** Fedora and EPEL ship an unrelated `snoopy`
(it logs commands to syslog) with a higher version, 2.5.2. So `dnf upgrade` and
GNOME Software can offer it as an update, which would replace this one. Exclude
it from every repository that has it: on Fedora, add this line to the sections
`[fedora]` in `/etc/yum.repos.d/fedora.repo` and `[updates]` in
`/etc/yum.repos.d/fedora-updates.repo`, and with EPEL to `[epel]` in its file:

```ini
excludepkgs=snoopy
```

With dnf5 (Fedora 41 or later), this command does the same for dnf. It leaves
those files alone and writes to `/etc/dnf/repos.override.d/`, which GNOME
Software may not read on older releases of Fedora:

```bash
sudo dnf config-manager setopt fedora.excludepkgs=snoopy updates.excludepkgs=snoopy
```

Installing or upgrading from the rpm of a release, as above, is not affected.

The packages install `/usr/bin/snoopy`, the user unit
`/usr/lib/systemd/user/snoopy.service` and
`/usr/share/doc/snoopy/snoopy.conf.example`, and recommend `ffmpeg`. They
also install the optional [snoopy-attest](#supervised-desktops-snoopy-attest)
attestor (`/usr/bin/snoopy-attest`, its system unit, `attest.conf.example`
and `attestation.md` under `/usr/share/doc/snoopy/`), the optional
[snoopy-hub](#web-index-of-all-screens-snoopy-hub) (`/usr/bin/snoopy-hub`,
`/usr/lib/systemd/system/snoopy-hub.service`, `hub.conf.example` and
`hub.md` under `/usr/share/doc/snoopy/`) and the optional
[snoopy-camera](#watch-the-screen-snoopy-camera)
(`/usr/bin/snoopy-camera`, its system unit, `camera.conf.example`,
`camera.md` and, for its optional activity classification,
`/usr/lib/snoopy/libonnxruntime.so`). `snoopy-camera` needs glibc 2.34 or later
(Fedora 35, Debian 12, Ubuntu 22.04); the others need no libraries. They do
**not** enable any of these services; that is the administrator's or user's choice. The
unit is `WantedBy=` and `PartOf=graphical-session.target`, so once enabled it
starts and stops with your GNOME session (not on SSH or TTY logins).

```bash
systemctl --user enable --now snoopy.service   # your user, now (not as root)
sudo systemctl --global enable snoopy.service  # or every user, at next login
journalctl --user -u snoopy.service -f         # logs (without telemetry)
```

**Login screens.** A global enable also reaches the display manager's own
user manager. The unit skips the GDM login screen (`ConditionGroup=!gdm`;
the unit is simply not started, not failed), and snoopy itself exits with
status 0 in any display manager's greeter session (logind session class
`greeter`). To skip another display
manager's user in the unit as well, add a drop-in with
`sudo systemctl --global edit snoopy.service`, or a file such as
`/etc/systemd/user/snoopy.service.d/greeter.conf`:

```ini
[Unit]
ConditionGroup=!sddm
```

**Tarball** (any distribution):

```bash
wget https://github.com/goodtune/snoopy/releases/download/v0.1.0/snoopy_0.1.0_Linux_x86_64.tar.gz
tar -xzf snoopy_0.1.0_Linux_x86_64.tar.gz
sudo install -m 0755 snoopy /usr/bin/snoopy
sudo install -m 0644 snoopy.service /usr/lib/systemd/user/snoopy.service
sudo install -Dm 0644 snoopy.conf.example /usr/share/doc/snoopy/snoopy.conf.example
systemctl --user daemon-reload
systemctl --user enable --now snoopy.service
snoopy -version
```

### Upgrading to the release after 0.9.0

Nothing has to change in a configuration that works with 0.9.0. New are:

- **If activity classification is on, the camera now also saves each picture that
  it classifies**, as a JPEG in `/var/lib/snoopy-camera/frames`, for 30 days like
  the video ([saved frames](docs/camera.md#saved-frames)). What it was classified as is
  not saved. To keep none, set `SNOOPY_CAMERA_FRAMES=0` in `camera.conf` before
  you upgrade.
- Saved video has the time of day inside the file, to fractions of a second
  ([details](docs/camera.md#the-time-of-day-in-a-video)). Files from before have only the
  one in their name.
- [The archive](docs/camera.md#the-archive): video and frames by date and time, over
  HTTP and for AI assistants over MCP, on the camera and for all cameras on
  [the hub](docs/hub.md#the-past-of-all-screens-mcp). It is off until you set its
  tokens.

### Upgrading to 0.9.0

Nothing has to change in the configuration. What is new concerns only the
camera's optional
[activity classification](docs/camera.md#activity-classification) with a remote
model (`SNOOPY_CAMERA_ACTIVITY=remote`):

- It can name two activities when two windows split the screen. Each then adds
  0.5 to `snoopy.camera.activity.classifications`, so its values can be
  fractions. The metric is now a floating-point counter with the same name, unit
  and attributes. Sums and shares stay right; a panel that assumes whole numbers
  may not.
- Code in a terminal, in an editor, a diff or a coding assistant, now counts as
  `software_development`, and `terminal` is everything else there. Expect the
  first to rise and the second to fall at the upgrade. The local model has not
  changed, and still tends to call both `terminal`.
- A request costs about a fifth more
  ([figures](docs/camera.md#what-it-costs)).

The model that `fetch-model` or `import-model` installed stays valid.

### Upgrading to 0.8.0

Nothing has to change in a configuration that works with 0.7.0. What is new
concerns only the camera's optional
[activity classification](docs/camera.md#activity-classification):

- `SNOOPY_CAMERA_ACTIVITY` now takes `off` (the default), `local` or `remote`.
  The values of 0.7.0 still work: `1`, `true` and `yes` mean `local`, and `0`,
  `false` and `no` mean `off`. Nothing but `remote` sends pictures anywhere. The
  model that `fetch-model` or `import-model` installed stays valid.
- If you have it on and export metrics: `snoopy.camera.activity.classifications`
  and `snoopy.camera.activity.inference.duration` now have an attribute
  `source` (`local` or `remote`), so they are new series. Queries that sum by
  `activity`, as in the [telemetry guide](docs/telemetry.md#camera), still work.

### Upgrading to 0.7.0

The recorder no longer has a web page, an RTSP stream or an mDNS
advertisement of its own; `snoopy-camera` shows the picture instead. Recording
goes on as before, without any change. A recorder that is running stays the old
one until the user logs in again or runs `systemctl --user restart
snoopy.service`. To keep watching:

1. On each desktop, [enable snoopy-camera](#watch-the-screen-snoopy-camera).
   Its user name and password are in `/etc/snoopy/camera.conf`.
2. Point viewers at it, and change the firewall:

   | Until 0.6 (recorder) | From 0.7.0 (`snoopy-camera`) |
   | --- | --- |
   | Web page, `http://HOST:8900/` | [snoopy-hub](docs/hub.md), or one picture at `http://HOST:8000/onvif/snapshot.jpg` |
   | RTSP, `rtsp://HOST:8554/` | `rtsp://HOST:8555/`, always with a sign-in ([VLC](docs/camera.md#watch-in-vlc)) |
   | mDNS `_snoopy._tcp` of each user | `_snoopy._tcp` of the computer, port 8000 |
   | mDNS `_rtsp._tcp` of each user | `_rtsp._tcp` of the computer, port 8555: VLC lists it and asks for the sign-in |

3. In the hub, add the desktops' sign-ins to `SNOOPY_HUB_CAMERA_LOGINS`, and
   change entries in `SNOOPY_HUB_STATIC` that name port 8900 or `rtsp=8554`.
   Entries without a port now mean 8000.
4. Remove the settings that are gone from `/etc/snoopy/snoopy.conf` and
   `~/.config/snoopy/snoopy.conf`: `SNOOPY_ADDR`, `SNOOPY_PORT`,
   `SNOOPY_IMAGE_INTERVAL`, `SNOOPY_IMAGE_CACHE_SIZE`, `SNOOPY_RTSP` and every
   `SNOOPY_RTSP_*`. Until then the recorder ignores them, whatever their
   value, and names them in one warning when it starts. The same goes for
   their command-line flags, which a later release may refuse.

The pictures that the web page left in `~/.cache/snoopy/images` need no
attention: each user's recorder deletes them when it starts, and the directory
if nothing else is in it. Recordings, other files there and a directory that is
a symbolic link are left alone.

The mobile app is discontinued. The last release with an Android APK is 0.6.0,
and the app does not work with 0.7.0 desktops, which ask for a sign-in: use
[snoopy-hub](docs/hub.md) in the phone's browser.

Several people can now be logged in to one computer: each has a recorder, and
none of them needs a port that another one has.

Every component can now send metrics, logs and traces to an OpenTelemetry
collector; see [Telemetry](#telemetry). It is off until you configure it. An
`OTEL_EXPORTER_OTLP_ENDPOINT` that is already in a component's environment turns
it on, and its logs then go to the collector instead of the journal. To keep
them in the journal, set `OTEL_LOGS_EXPORTER=none`.

### How recording works

Each segment is written by GNOME Shell to `-out` using `-template`. GNOME
Shell allows only one screencast per D-Bus client, so the recorder opens two
session-bus connections and alternates between them: at each rotation it
starts the next segment on the idle connection, then stops the current one,
so consecutive files briefly overlap and there is no gap. `-pause` is only a
settle time after the stop. If the second connection cannot start a
recording, the recorder falls back to stop, pause, start on the same
connection, which leaves a gap of roughly `-pause`.

**Lock, suspend and stalls.** While the screen is locked GNOME Shell ends
every screencast and refuses new ones. The recorder follows
`org.gnome.ScreenSaver.ActiveChanged`, the screencast `Error` signal and
logind's `PrepareForSleep`: it waits while locked (also at startup) and
starts a fresh segment as soon as the screen is unlocked or the machine
resumes. As a
fallback, a segment file that has not grown for `-stall-timeout` while
unlocked is restarted (at most once per timeout); a static screen grows
slowly, so an occasional extra segment on an idle desktop is expected.

**Slow or refused starts.** After a login on a busy machine GNOME Shell can
take minutes to start a recording. It works through requests one by one, also
those nobody waits for any more, so the recorder sends one and waits for the
answer, however late. After 2 minutes it logs that it is waiting; after 10 it
drops the request by closing its D-Bus connection, and asks again. A refused
start is retried after 5 seconds, doubling to 60 (once after half a second
when the screen was just unlocked or the machine resumed). Each such spell
gets one log line, and another when recording starts.

**Live picture.** GNOME Shell records MP4 (H.264) or WebM (VP8), whichever
works on the machine. With `ffmpeg` installed the recorder decodes the segment
it is recording while it is being written, and sends `snoopy-camera` one
picture a second. It starts again if GNOME deletes the file and creates it anew
under the same name. Recordings from before the recorder started, for example
from the last login, are never shown. If a part of an MP4 recording stops the
decoder three times at the same frame, the recorder logs a warning and goes on
from the newest keyframe. WebM recordings from GNOME have only one keyframe, so
there the picture may have to wait for the next segment. While `snoopy-camera`
is not running the recorder just records: it says so once in its log, and
connects when the service appears. Without `snoopy-camera` on the computer, set
`SNOOPY_CAMERA_SOCKET=none`: the recording is then not decoded at all.
The recorder logs `WARNING: live view is stale` when no picture was decoded for
a minute while the recording grows and the session is unlocked, and again when
there are new ones.

### Exit status and restarts

Exit status is `0` when stopped by SIGINT/SIGTERM (e.g. `systemctl --user
stop`), `1` on errors including loss of the D-Bus session connection, and `2`
on invalid flags or `SNOOPY_*` values. The recorder always stops the active
screencast before exiting. A periodic health
check (`org.freedesktop.DBus.Peer.Ping`) notices a lost session bus; the
server then exits with status 1 and `Restart=on-failure` starts a fresh
instance after 10 seconds, with no limit on the number of restarts. Status 2
is not restarted.

In a display manager's greeter session snoopy logs `Not recording: this is a
display-manager greeter session` and exits 0, so the unit ends up inactive
(see [Login screens](#install)). Likewise, when the user has only
text sessions (a virtual console or SSH, logind type `tty`), there is no
GNOME Shell to record: the unit is `WantedBy=graphical-session.target` and
is not started for them, and if it is started explicitly (for example by
configuration management) snoopy logs `Not recording: this user has only
text sessions` and exits 0 instead of failing and restarting. It starts with
the user's next graphical session. If GNOME Shell refuses to record
with `Saving to disk is disabled` (the `org.gnome.desktop.lockdown
disable-save-to-disk` setting), snoopy does not exit: it logs once, retries
every minute and logs again when recording starts. Any other failure to start a recording, the first one included, is
retried as well (see [How recording works](#how-recording-works)) and is never
a reason to exit.

## Configuration

Each flag has an environment variable (`SNOOPY_` plus the upper-cased flag
name, `-` becoming `_`). Precedence: command-line flag, then environment
variable, then built-in default; `snoopy -help` shows the effective defaults.
Empty variables count as unset; an invalid value exits with status 2. The
service reads optional files `/etc/snoopy/snoopy.conf` (all users), then
`~/.config/snoopy/snoopy.conf` (your user, overriding), unless
[managed mode](#managed-mode) is on; start from
`/usr/share/doc/snoopy/snoopy.conf.example` and restart the service.

| Flag | Environment variable | Default | Description |
| --- | --- | --- | --- |
| `-out` | `SNOOPY_OUT` | `~/.cache/snoopy/video` | Directory for recorded video segments. Each user needs one they can write to, so leave it unset for all users of a shared computer |
| `-segment` | `SNOOPY_SEGMENT` | `30m` | Duration of each recording segment |
| `-pause` | `SNOOPY_PAUSE` | `1s` | Settle time after stopping the previous segment (see [How recording works](#how-recording-works)) |
| `-template` | `SNOOPY_TEMPLATE` | `screen-%d-%t.webm` | Filename template passed to GNOME Shell |
| `-health-check` | `SNOOPY_HEALTH_CHECK` | `15s` | Interval between D-Bus connection health checks (and stall checks) |
| `-stall-timeout` | `SNOOPY_STALL_TIMEOUT` | `5m` | Restart the segment if its file has not grown for this long while unlocked; `0` disables |
| `-camera-socket` | `SNOOPY_CAMERA_SOCKET` | `/run/snoopy-camera/frames.sock` | Local socket of [snoopy-camera](#watch-the-screen-snoopy-camera), which gets the pictures while it is running; `none` sends it nothing and does not decode the recording |
| `-keep-recordings` | `SNOOPY_KEEP_RECORDINGS` | `true` | `false` deletes each recording once snoopy-camera has saved all of it in its own place |
| `-version` | | | Print version information and exit |

The settings of the recorder's former web page and RTSP stream are
[ignored with a warning](#upgrading-to-070).

Unless `-keep-recordings` is off, recorded segments are never deleted by Snoopy; prune `~/.cache/snoopy/video`
yourself (for example with a systemd timer or `find -mtime`).

### Managed mode

On a supervised desktop the per-user file and flags would let the user
override the administrator. `SNOOPY_MANAGED=1` in `/etc/snoopy/snoopy.conf`
makes that file final: Snoopy reads it itself and uses only its `SNOOPY_*`
and `OTEL_*` ([telemetry](#telemetry)) keys plus built-in defaults, ignoring
`~/.config/snoopy/snoopy.conf`, other `SNOOPY_*` and `OTEL_*` variables and
flags (it logs the names it ignored). The file must
be owned by root and not group- or world-writable, or Snoopy warns and runs
unmanaged; invalid values exit with status 2.

```bash
printf 'SNOOPY_MANAGED=1\nSNOOPY_OUT=/srv/snoopy/alice\n' | sudo tee /etc/snoopy/snoopy.conf
sudo chown root:root /etc/snoopy/snoopy.conf && sudo chmod 0644 /etc/snoopy/snoopy.conf
```

`SNOOPY_MANAGED` accepts `1`, `true` or `yes` (any case) to turn it on and
`0`, `false`, `no` or empty to leave it off; any other value exits with
status 2.

Managed mode cannot stop a user from stopping or overriding the user unit;
pair it with the root `snoopy-attest` service (see
[Supervised desktops: snoopy-attest](#supervised-desktops-snoopy-attest)),
which checks that recording is happening to the configured location.

## Watch the screen: snoopy-camera

`snoopy-camera` is an optional system service that shows the computer's screen
on the network as an ONVIF network camera: H.264 over RTSP, with motion events
when something changes on the screen. It is made for UniFi Protect and uses the
parts of ONVIF Profile S that such recorders need; VLC and
[snoopy-hub](#web-index-of-all-screens-snoopy-hub) show the same picture. It
belongs to the computer, not to a user: the camera is there from boot, and
shows the screen of whoever is using the computer. When nobody is logged in,
the session is locked or the recorder has stopped, the picture says so; while
nobody is using the computer it shows a dashboard of the machine. It also saves
the video where the user cannot delete it. It always requires a user name and
password.

```bash
sudo install -m 0600 /usr/share/doc/snoopy/camera.conf.example /etc/snoopy/camera.conf
sudoedit /etc/snoopy/camera.conf                    # set the user name and password
sudo systemctl enable --now snoopy-camera.service
```

| Port | For |
| --- | --- |
| 8000/tcp | ONVIF, still pictures and snoopy-hub |
| 8555/tcp | RTSP, for example `rtsp://HOST:8555/` in VLC |
| 3702/udp | ONVIF discovery |

It can also count what the screen is used for (gaming, web browsing, messaging
and so on). That is off by default. It can be worked out on the computer itself,
with a model that `sudo snoopy-camera fetch-model` downloads, or by a remote
model through the Anthropic Messages API or your own gateway. **The remote one
gets pictures of the whole screen**, so nothing but your setting turns it on: see
[activity classification](docs/camera.md#activity-classification).

A program or an AI assistant can ask for what was saved by date and time, such as
the video from 16:00 to 16:10 or the picture at 16:05, over HTTP or the Model Context
Protocol. That is off until you set a token for it, because it opens the last 30
days of the screen: see [the archive](docs/camera.md#the-archive).

See [docs/camera.md](docs/camera.md) for adopting it in a video recorder, the
settings, firewall, security notes and troubleshooting.

## Supervised desktops: snoopy-attest

`snoopy-attest` is an optional root system service for supervised desktops.
From outside the user session (logind, `/proc`, the filesystem) it verifies
that the packaged recorder `/usr/bin/snoopy` is running in
[managed mode](#managed-mode) as the user's `snoopy.service`, and that GNOME's
screencast service is writing the newest segment in the expected output
directory (`SNOOPY_OUT` from `/etc/snoopy/snoopy.conf`, else
`~/.cache/snoopy/video`). It then reports a state (`recording`, `locked`,
`no_session`, `degraded`, `absent`) over mutually authenticated TLS to a
KProxy presence endpoint, which can allow or block the desktop's traffic.

> [!NOTE]
> The KProxy side is not implemented yet (tracked in the KProxy repository).
> Today the attestor is useful for monitoring with `snoopy-attest check` and
> `/run/snoopy-attest/state.json`, and for enrolling devices ahead of
> enforcement.

| Path | What it is |
| --- | --- |
| `/usr/bin/snoopy-attest` | The attestor binary |
| `/usr/lib/systemd/system/snoopy-attest.service` | System unit, installed but **not enabled** by the package |
| `/etc/snoopy/attest.conf` | Configuration you create from `/usr/share/doc/snoopy/attest.conf.example` |
| `/var/lib/snoopy-attest/` | Device key and certificate (root only) |
| `/run/snoopy-attest/state.json` | Latest evaluation and heartbeat result (world-readable) |

Commands (as root): `snoopy-attest keygen` creates the device key and
self-signed certificate, `snoopy-attest pin` prints its SPKI pin to register
in KProxy, and `snoopy-attest check` runs every check once and prints the
state (exit status 0 means `recording`). After a package upgrade the user's
running recorder is still the old, deleted binary, so the state is `absent`
(`exe_mismatch`) until snoopy restarts (`systemctl --user restart
snoopy.service` or a new login). See [docs/attestation.md](docs/attestation.md)
for the threat model and its limits, the checks, the heartbeat protocol and
the setup runbook.

## Web index of all screens: snoopy-hub

`snoopy-hub` is an optional system service for an always-on Linux host on the
same LAN (with avahi-daemon). It finds the desktops that run
[snoopy-camera](#watch-the-screen-snoopy-camera) over mDNS (or from
`SNOOPY_HUB_STATIC`), and serves over HTTPS on port 443 an index of live
tiles, a full-window view of one screen, a bookmarkable wall of a chosen set
of screens, and `rtsp://` links to open in VLC. Browsers only talk to the hub,
which keeps a single connection to each desktop. It uses a self-signed
certificate unless you give it one (or run it behind a reverse proxy), and it
aggregates every screen it can find: set
`SNOOPY_HUB_USER`/`SNOOPY_HUB_PASSWORD` in `/etc/snoopy/hub.conf`, and the
desktops' own sign-ins in `SNOOPY_HUB_CAMERA_LOGINS`.

```bash
sudo install -m 0600 /usr/share/doc/snoopy/hub.conf.example /etc/snoopy/hub.conf
sudo systemctl enable --now snoopy-hub.service   # then open https://<host>/
```

It can also be one MCP server for what all the cameras have saved
([the past of all screens](docs/hub.md#the-past-of-all-screens-mcp)).

See [docs/hub.md](docs/hub.md) for configuration, TLS options, firewall
ports, security notes and the hub's API.

## Telemetry

The recorder, `snoopy-camera`, `snoopy-hub` and `snoopy-attest` can send
metrics, logs and traces to an OpenTelemetry collector such as Grafana Alloy:
whether recording works and how fresh the picture is, what the camera shows,
which desktops are online, what is attested. Off by default; to turn it on, add
the collector's OTLP/HTTP address to the component's configuration file and
restart it:

```bash
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318
```

The component's logs then go to the collector **instead of the journal**, so look
for them in your log backend, such as Loki. The journal keeps start-up, fatal
errors and, while the collector is away, every line.

A collector that is slow or away never affects a component, and neither
pictures, passwords, network addresses nor directories are sent. See
[docs/telemetry.md](docs/telemetry.md) for everything that is, for an Alloy
configuration and for supervised desktops.

## Development

Repository layout:

```
server/     The recorder (module root: go.mod, main.go, snoopy.service),
            the attestor (cmd/snoopy-attest, internal/attest), the hub
            (cmd/snoopy-hub, internal/hub) and the camera
            (cmd/snoopy-camera, internal/camera)
systemtest/ System tests of a running snoopy-camera (own Go module)
docs/       attestation.md (snoopy-attest design and runbook), hub.md and
            camera.md (snoopy-hub and snoopy-camera guides), all packaged
scripts/    Package install/remove scripts used by GoReleaser
assets/     Logo and shared images (Git LFS)
.github/    CI and release workflows
```

Image assets are stored in Git LFS; run `git lfs install` before cloning.

**Server side** (Go, see `server/go.mod` for the required version):

```bash
cd server
go test ./...
go run .                       # needs a GNOME session
golangci-lint run              # config in server/.golangci.yml
```

**System tests** of `snoopy-camera` with an independent ONVIF client, here or
against a real desktop: see [`systemtest/README.md`](systemtest/README.md).

**Packages** locally: `goreleaser release --snapshot --clean --skip=publish`
from the repository root writes the tarballs, rpm and deb to `dist/`. It needs
gcc, and its cross compiler for arm64 (`gcc-aarch64-linux-gnu`).

CI (`.github/workflows/`) runs gofmt, vet, tests, golangci-lint, govulncheck,
the system tests and a GoReleaser snapshot. Dependencies are kept current by
Renovate (`renovate.json`).

## Releasing

Snoopy is pre-1.0: flags and endpoints may change between minor
versions.

1. Use [Conventional Commits](https://www.conventionalcommits.org/)
   (`feat:`, `fix:`, `sec:`, `perf:`); release notes are generated from them.
2. Create the release from `main` (this creates the tag and triggers the
   `release` workflow): `gh release create v0.1.0 --target main --generate-notes`
3. GoReleaser appends the server tarballs, rpm, deb, checksums and install
   instructions to that release.

## License

[MIT](LICENSE)
