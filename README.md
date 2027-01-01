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
  ([snoopy-camera](#watch-the-screen-snoopy-camera)).
- **Hub** (`snoopy-hub`, optional, one per network): a web app on the usual
  HTTPS port that lists every desktop running `snoopy-camera` and shows their
  screens, one at a time or several together
  ([snoopy-hub](#web-index-of-all-screens-snoopy-hub)).
- **Attestor** (`snoopy-attest`, optional): a root service for supervised
  desktops that vouches that the screen is being recorded
  ([snoopy-attest](#supervised-desktops-snoopy-attest)).

There is also a **mobile app** (`mobile/`, Flutter).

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
  `snoopy-hub`.

**Mobile app**: Android (APK attached to each GitHub release), or iOS/macOS
built from source.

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
(`/usr/bin/snoopy-camera`, its system unit, `camera.conf.example` and
`camera.md`). They do
**not** enable any of these services; that is the administrator's or user's choice. The
unit is `WantedBy=` and `PartOf=graphical-session.target`, so once enabled it
starts and stops with your GNOME session (not on SSH or TTY logins).

```bash
systemctl --user enable --now snoopy.service   # your user, now (not as root)
sudo systemctl --global enable snoopy.service  # or every user, at next login
journalctl --user -u snoopy.service -f         # logs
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

### Upgrading to 0.7.0

The recorder no longer has a web page, an RTSP stream or an mDNS
advertisement of its own; `snoopy-camera` shows the picture instead. Recording
goes on as before, without any change. To keep watching:

1. On each desktop, [enable snoopy-camera](#watch-the-screen-snoopy-camera).
   Its user name and password are in `/etc/snoopy/camera.conf`.
2. Point viewers at it, and change the firewall:

   | Until 0.6 (recorder) | From 0.7.0 (`snoopy-camera`) |
   | --- | --- |
   | Web page, `http://HOST:8900/` | [snoopy-hub](docs/hub.md), or one picture at `http://HOST:8000/onvif/snapshot.jpg` |
   | RTSP, `rtsp://HOST:8554/` | `rtsp://HOST:8555/`, always with a sign-in ([VLC](docs/camera.md#watch-in-vlc)) |
   | mDNS `_snoopy._tcp` of each user | `_snoopy._tcp` of the computer, port 8000 |
   | mDNS `_rtsp._tcp` | None: enter the address in VLC |

3. In the hub, add the desktops' sign-ins to `SNOOPY_HUB_CAMERA_LOGINS`, and
   change entries in `SNOOPY_HUB_STATIC` that name port 8900 or `rtsp=8554`.
   Entries without a port now mean 8000.
4. Remove the settings that are gone from `/etc/snoopy/snoopy.conf` and
   `~/.config/snoopy/snoopy.conf`: `SNOOPY_ADDR`, `SNOOPY_PORT`,
   `SNOOPY_IMAGE_INTERVAL`, `SNOOPY_IMAGE_CACHE_SIZE`, `SNOOPY_RTSP` and every
   `SNOOPY_RTSP_*`. Until then the recorder ignores them, whatever their
   value, and names them in one warning when it starts. The same goes for
   their command-line flags, which a later release may refuse.
5. Delete what is left of the web page's pictures in each user's home:
   `rm -r ~/.cache/snoopy/images`.

Several people can now be logged in to one computer: each has a recorder, and
none of them needs a port that another one has.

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
keys plus built-in defaults, ignoring `~/.config/snoopy/snoopy.conf`, other
`SNOOPY_*` variables and flags (it logs the names it ignored). The file must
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

See [docs/hub.md](docs/hub.md) for configuration, TLS options, firewall
ports, security notes and the hub's API.

## Mobile app

> [!NOTE]
> The app finds servers over mDNS, which needs the server
> [exposed on the LAN](#expose-on-the-lan) (`SNOOPY_ADDR=0.0.0.0`). With the
> default loopback bind (`127.0.0.1`) the server is neither reachable from the
> phone nor advertised.

**Install (Android):** download `snoopy_<version>_android.apk` from the
[releases page](https://github.com/goodtune/snoopy/releases) and open it on
the device (allow installing from unknown sources). If a release was built
without the signing secrets, its APK is debug-signed: it installs fine, but
you must uninstall a differently signed build first.

**Use:**

1. The selector screen lists Snoopy servers found via mDNS/Bonjour. The server
   must be [exposed on the LAN](#expose-on-the-lan) (with the default
   `127.0.0.1` bind it is neither reachable nor advertised), and the phone must
   be on the same network segment.
2. Tap a server to open the full-screen viewer. New frames arrive over SSE
   (the app reconnects with backoff if the stream drops, and closes the
   connection when you leave the viewer) and are cached on the device; swipe to move through history and save a frame to
   the photo library.
3. The cleanup screen shows cached frames per server and deletes them.

**Permissions:** local network access (Bonjour/mDNS discovery; iOS prompts for
this), Wi-Fi multicast (Android), and photo library or storage access (only
when saving to the gallery).

The app identifier is `network.touchtechnology.snoopy`.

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
mobile/     Flutter app (android, ios, macos)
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

**Mobile** (Flutter 3.47.9 or newer; see [`mobile/README.md`](mobile/README.md) for
release builds, signing and permissions):

```bash
cd mobile
flutter pub get
flutter test
flutter run
```

**Packages** locally: `goreleaser release --snapshot --clean --skip=publish`
from the repository root writes the tarballs, rpm and deb to `dist/`.

CI (`.github/workflows/`) runs gofmt, vet, tests, golangci-lint, govulncheck,
the system tests and a GoReleaser snapshot for server changes, and format, analyze, tests and
an Android debug build for mobile changes. Dependencies are kept current by
Renovate (`renovate.json`).

## Releasing

Snoopy is pre-1.0: flags, endpoints and app behaviour may change between minor
versions.

1. Use [Conventional Commits](https://www.conventionalcommits.org/)
   (`feat:`, `fix:`, `sec:`, `perf:`); release notes are generated from them.
2. Create the release from `main` (this creates the tag and triggers the
   `release` workflow): `gh release create v0.1.0 --target main --generate-notes`
3. GoReleaser appends the server tarballs, rpm, deb, checksums and install
   instructions to that release, then the Android APK is attached to it.

To sign the APK with a release key, set these repository secrets (otherwise
the APK is debug-signed and suitable only for sideloading):

| Secret | Contents |
| --- | --- |
| `ANDROID_KEYSTORE_BASE64` | The upload keystore (`.jks`), base64-encoded (`base64 -w0 upload-keystore.jks`) |
| `ANDROID_KEYSTORE_PASSWORD` | Keystore password |
| `ANDROID_KEY_ALIAS` | Key alias |
| `ANDROID_KEY_PASSWORD` | Key password |

## License

[MIT](LICENSE)
