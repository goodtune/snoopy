# snoopy-hub

`snoopy-hub` is an optional web app that lists every desktop on the network
that runs [snoopy-camera](camera.md) and shows their screens: all of them as a
live grid, one screen as large as the browser allows, or a chosen set together
on a bookmarkable "wall". Each has an `rtsp://` link to open in
[VLC](camera.md#watch-in-vlc).

It finds desktops by browsing mDNS (`_snoopy._tcp`, through avahi-daemon) and,
where mDNS does not reach, from a static list. Browsers only ever talk to the
hub: it keeps one connection to each desktop's snoopy-camera, caches the
newest frame and relays it to any number of viewers, so a wall of screens and
many viewers do not add load on the desktops, and pages served over HTTPS
never load plain-HTTP content.

> [!WARNING]
> The hub aggregates **every screen it can find** in one place. Anyone who
> can open it can watch them all. Set `SNOOPY_HUB_USER` and
> `SNOOPY_HUB_PASSWORD`, or put it behind a reverse proxy with single
> sign-on, and limit who can reach it. Without credentials it logs a warning
> at every start.

## Where to run it

Any always-on Linux host on the same LAN (the same multicast segment) as the
desktops: a small server, a NAS, a Raspberry Pi, or one of the desktops. It
needs:

- systemd (it runs as a system service with a dynamic, unprivileged user),
- `avahi-daemon` running, for mDNS discovery (`sudo apt install
  avahi-daemon` or `sudo dnf install avahi`). Without it the hub still runs,
  lists the static entries and keeps retrying discovery,
- TCP access to each desktop's snoopy-camera port (8000 by default).

It does not need a GNOME session, ffmpeg, root, or a container runtime. In a
container it would need the host's system D-Bus socket (for Avahi) or
`SNOOPY_HUB_STATIC`; no container image is provided.

## Install and enable

The snoopy packages install the hub alongside the recorder (see the
[README](../README.md#install)) but do not enable it:

| Path | What it is |
| --- | --- |
| `/usr/bin/snoopy-hub` | The hub binary |
| `/usr/lib/systemd/system/snoopy-hub.service` | System unit, installed but **not enabled** |
| `/etc/snoopy/hub.conf` | Configuration you create from `/usr/share/doc/snoopy/hub.conf.example` |
| `/var/lib/snoopy-hub/` | Generated self-signed certificate (`cert.pem`, `key.pem` 0600) |

```bash
sudo install -m 0600 /usr/share/doc/snoopy/hub.conf.example /etc/snoopy/hub.conf
sudo editor /etc/snoopy/hub.conf          # at least SNOOPY_HUB_USER / _PASSWORD
sudo systemctl enable --now snoopy-hub.service
journalctl -u snoopy-hub.service -f      # shows the certificate fingerprint and each desktop
```

With [telemetry](telemetry.md#where-the-logs-are) on, these lines go to the
collector instead of the journal.

Then open `https://<hub-host>/`. Package upgrades restart the hub only if it
is running; removing the package disables it.

From the tarball, install `snoopy-hub` to `/usr/bin/`, `snoopy-hub.service`
to `/usr/lib/systemd/system/` and run `sudo systemctl daemon-reload` first.

## What the desktops need

[snoopy-camera](camera.md#install-and-enable), installed and enabled on each
desktop. It asks for a sign-in, is there before anyone logs in, and shows how
the computer is doing while nobody uses it. It advertises itself over mDNS
(with Avahi running on the desktop).

- Give the hub the user name and password from each desktop's `camera.conf`:
  `SNOOPY_HUB_CAMERA_LOGINS=desk=viewer:secret,laptop=viewer:other-secret`,
  by the desktop's name in the hub or its host name. `*` stands for all
  others.
- Their firewall must let the hub reach 8000/tcp.
- Desktops on other subnets or behind a VPN, where mDNS does not reach, go in
  `SNOOPY_HUB_STATIC` by address:
  `SNOOPY_HUB_STATIC=desk=192.0.2.20:8000;rtsp=8555,bob=10.0.5.12`. The port
  defaults to 8000; `rtsp=` adds the RTSP link.

Until 0.6 the hub could also read the recorder itself, on port 8900. The
recorder no longer listens there: enable snoopy-camera on those desktops, and
change or remove `:8900` and `;rtsp=8554` in `SNOOPY_HUB_STATIC` (a desktop
still on 0.6 needs `:8900`, which used to be the default). Desktops found over
mDNS have a new id, because they are now named after the computer and not its
user: make bookmarks of them again.

## Configuration

Each setting is a flag with an environment variable (`SNOOPY_HUB_` plus the
upper-cased flag name, `-` becoming `_`). Precedence: flag, then environment,
then default; `snoopy-hub -help` shows the effective defaults. The unit reads
`/etc/snoopy/hub.conf` (`EnvironmentFile=` syntax). Empty values count as
unset; invalid values exit with status 2.

| Flag | Environment variable | Default | Description |
| --- | --- | --- | --- |
| `-addr` | `SNOOPY_HUB_ADDR` | `0.0.0.0` | Bind address of the web listeners |
| `-https-port` | `SNOOPY_HUB_HTTPS_PORT` | `443` | HTTPS port |
| `-http-port` | `SNOOPY_HUB_HTTP_PORT` | `80` | HTTP port: redirects to HTTPS; `0` disables it. With `-plain-http` it serves the app |
| `-tls-cert` | `SNOOPY_HUB_TLS_CERT` | | PEM certificate chain; with `-tls-key`. Reloaded when the files change and on SIGHUP (`systemctl reload snoopy-hub`). Empty: self-signed certificate |
| `-tls-key` | `SNOOPY_HUB_TLS_KEY` | | PEM private key for `-tls-cert` |
| `-acme-directory` | `SNOOPY_HUB_ACME_DIRECTORY` | | ACME directory URL (`https://`) to obtain and renew the certificate from, with http-01 challenges on `-http-port`. Not with `-tls-cert` or `-plain-http`. See [TLS](#tls) |
| `-acme-domains` | `SNOOPY_HUB_ACME_DOMAINS` | host name | Comma-separated DNS names for the ACME certificate; defaults to the host name when it is fully qualified |
| `-acme-email` | `SNOOPY_HUB_ACME_EMAIL` | | Contact e-mail for the ACME account (optional) |
| `-plain-http` | `SNOOPY_HUB_PLAIN_HTTP` | `false` | Serve the app over plain HTTP on `-http-port`, behind a TLS-terminating reverse proxy |
| `-user` | `SNOOPY_HUB_USER` | | HTTP Basic user name; with `-password`. Empty: no authentication (logged as a warning) |
| `-password` | `SNOOPY_HUB_PASSWORD` | | HTTP Basic password; never logged or shown by `-help` (prefer the variable: command lines are visible to local users) |
| `-static` | `SNOOPY_HUB_STATIC` | | Desktops to list without mDNS: `name=host[:port][;rtsp=PORT],...` (port 8000 by default; IPv6 in brackets) |
| `-camera-logins` | `SNOOPY_HUB_CAMERA_LOGINS` | | Sign-ins for the desktops, from their `camera.conf`: `name=user:password,...` by name or host name, `*` for all others; never logged or shown by `-help` |
| (none) | `SNOOPY_HUB_MCP_TOKEN` | | Turns on [the MCP server](#the-past-of-all-screens-mcp) for what the desktops have saved, and opens it; at least 24 characters, never logged. Needs the next one |
| (none) | `SNOOPY_HUB_CAMERA_ARCHIVE_TOKENS` | | The desktops' archive tokens, from their `camera.conf`: `name=token,...`, with names as in `-camera-logins`; never logged |
| `-probe-interval` | `SNOOPY_HUB_PROBE_INTERVAL` | `15s` | Health-check interval per desktop (minimum `1s`) |
| `-state-dir` | `SNOOPY_HUB_STATE_DIR` | `/var/lib/snoopy-hub` | Where the self-signed certificate, and the ACME account and certificate (`acme/`), are kept |
| `-version` | | | Print version information and exit |

Exit status: `0` on SIGINT/SIGTERM, `1` on runtime errors (for example a port
that cannot be bound; `Restart=on-failure` retries), `2` on invalid settings.

## TLS

**Self-signed (default).** Without `-tls-cert`/`-tls-key` the hub creates an
ECDSA P-256 certificate for the host name, `<hostname>.local`, `localhost`
and the host's addresses, valid for 397 days and renewed automatically 30
days before expiry. It is kept in `/var/lib/snoopy-hub/` and reused across
restarts; delete both files and restart to make a new one (for example after
renaming the host). Browsers warn until you trust it: compare the SHA-256
fingerprint in the log (or `sudo openssl x509 -in
/var/lib/snoopy-hub/cert.pem -noout -fingerprint -sha256`) with the one the
browser shows, then accept it or import `cert.pem` into the viewers' trust
stores. HSTS is not sent with a self-signed certificate.

**Your own certificate** (internal CA, or an external ACME client, e.g.
certbot or lego with a DNS challenge for a LAN-only name). The service runs as a dynamic user, which
cannot read a root-only key, so hand the files to it with systemd
credentials (`sudo systemctl edit snoopy-hub.service`, systemd 250 or later):

```ini
[Service]
LoadCredential=cert.pem:/etc/letsencrypt/live/hub.example.net/fullchain.pem
LoadCredential=key.pem:/etc/letsencrypt/live/hub.example.net/privkey.pem
Environment=SNOOPY_HUB_TLS_CERT=%d/cert.pem SNOOPY_HUB_TLS_KEY=%d/key.pem
```

Credentials are copied when the service starts, so restart it after a
renewal (certbot: `--deploy-hook "systemctl restart snoopy-hub"`). Files the
service can read directly are instead reloaded when they change or on
`systemctl reload snoopy-hub`. With your own certificate the hub sends
`Strict-Transport-Security`.

**ACME (built in).** Set `SNOOPY_HUB_ACME_DIRECTORY` to the directory URL of
an ACME server the viewers' systems already trust, such as a HashiCorp Vault
PKI role with ACME enabled:

```sh
SNOOPY_HUB_ACME_DIRECTORY=https://vault.example.net:8200/v1/pki/roles/web/acme/directory
SNOOPY_HUB_ACME_DOMAINS=hub.example.net
```

The hub requests one certificate for all the names and answers the CA's
**http-01** challenges on `-http-port`. The CA always connects to port 80 of
each name, so leave `SNOOPY_HUB_HTTP_PORT=80` (or forward port 80 to it) and
allow port 80 through the firewall. The HTTPS port can be anything. Other
challenge types are not used: tls-alpn-01 would need the HTTPS port to be
443. The certificate is renewed two thirds into its validity (a 7-day
certificate after about 4.7 days, a 90-day one after 60 days). A failed
request is logged and retried after 1 minute, then doubling up to 1 hour.
The account key, certificate and key are kept in `/var/lib/snoopy-hub/acme/`
and reused across restarts. Until the first certificate is issued (or if the
CA cannot be reached and there is none yet), the hub serves the self-signed
certificate. The hub must trust the CA's own TLS certificate through the
system trust store. The hub sends `Strict-Transport-Security` in this mode.

**Reverse proxy.** To put the hub behind nginx, Caddy, Traefik or an SSO
proxy, set `SNOOPY_HUB_PLAIN_HTTP=1`, `SNOOPY_HUB_ADDR=127.0.0.1` and
`SNOOPY_HUB_HTTP_PORT=8080` (any port), and proxy to it. Disable response
buffering for `/api/events` and `/s/*/sse` (nginx: `proxy_buffering off;`,
the hub also sends `X-Accel-Buffering: no`) and allow long-lived responses
(`proxy_read_timeout 1h;`; the hub sends a keep-alive comment every 25 s).

## Using it

- **Index** (`/`): every online screen as a live tile with its name, host,
  the age of the last frame and an **RTSP** link plus **Copy** button.
  Offline desktops are listed underneath. Tiles update without reloading.
- **One screen** (`/view/<id>`): the screen as large as the window allows,
  with name, host, version, frame age, **Fullscreen** (or `f`), and
  **Previous**/**Next** between online screens (or the arrow keys).
- **A set together**: press **Select** on the index, tick screens and press
  **View selected**. The wall (`/wall?s=<id>,<id>,...`) is a URL you can
  bookmark; it arranges the screens to fill the window (1, 2, 2x2, 3x2,
  3x3, ...) and has a fullscreen button. `/wall` alone shows every online
  screen.
- **RTSP links** use the desktop's `.local` host name, which works from
  machines that resolve mDNS names (macOS, iOS, Linux with nss-mdns,
  Windows 10 and later in most cases); the single view also offers the IP
  form. Links never contain credentials: VLC asks for the user name and
  password from the desktop's `camera.conf`. The stream goes straight from the
  viewer to the desktop, not through the hub.

Ids are derived from the instance name and host, so bookmarks keep working
while the desktop keeps its name.

### The past of all screens: MCP

The hub can also answer questions about what the desktops have *saved*: video and
frames, by date and time, from each snoopy-camera's
[archive](camera.md#the-archive). It does so as one
[Model Context Protocol](https://modelcontextprotocol.io/) server, at `/mcp`, for AI
assistants and other MCP clients. The pictures stay on the desktops; the hub asks for
them when somebody asks the hub, and keeps nothing.

> [!WARNING]
> Whoever has the hub's token can look back at **30 days of every one of these
> screens**. Tell the people who use the computers, and only list the desktops that
> this is for.

It is off until both of these are in `/etc/snoopy/hub.conf`:

```sh
# For clients of the hub: openssl rand -hex 32
SNOOPY_HUB_MCP_TOKEN=...
# SNOOPY_CAMERA_ARCHIVE_TOKEN from each desktop's camera.conf
SNOOPY_HUB_CAMERA_ARCHIVE_TOKENS=desk=...,laptop=...
```

The desktops need their usual sign-in in `SNOOPY_HUB_CAMERA_LOGINS` too: without it the
hub takes them to be offline. Then, for example:

```bash
claude mcp add --transport http screens https://hub.example.net/mcp --header "Authorization: Bearer $TOKEN"
```

An MCP client must trust the hub's certificate, which most do not if it is
[self-signed](#tls).

| Tool | Arguments | Answer |
| --- | --- | --- |
| `list_cameras` | | The desktops: `status` is `ok`, `offline`, or `no_token` if the hub has none for it |
| `list_segments` | `from`, `to`, `camera?`, `user?` | Saved video, for each desktop: when it was in use, and by whom |
| `list_frames` | `from`, `to`, `camera?`, `user?`, `limit?` | Saved frames, for each desktop |
| `get_frame` | `at`, `camera`, `user?`, `within?` | A frame, as a picture |
| `classify_frame` | `at`, `camera`, `user?`, `within?` | What that desktop's own model makes of it: one activity, or two that share the screen |
| `get_video` | `from`, `to`, `camera`, `user?`, `embed?` | An address to download the video from, for ten minutes |

`camera` is an id or a name from `list_cameras`. The lists ask all desktops if it is
left out; the others need it unless there is only one. Times, limits and what a video
covers are [as on the camera](camera.md#ask-for-it).

**A desktop that is switched off** cannot be asked. The lists then say `offline` for it
and have the others; the other tools say so. Nothing is lost: ask again when it is on.

**Video is downloaded through the hub**, from `/archive/download`, and not from the
desktop: the client needs to reach only the hub, over HTTPS, and never learns a
desktop's token or address. Whoever gets to see the address can watch that one
video until it expires, or the hub restarts. Behind a reverse proxy
(`SNOOPY_HUB_PLAIN_HTTP`), it must pass on `Host` and set `X-Forwarded-Proto:
https` for the address to be right, and pass on the header `Authorization`.

Both the hub and the desktop log each question: for which time and, in the
[local log](telemetry.md#where-the-logs-are), from which address.

### HTTP API

| Endpoint | Description |
| --- | --- |
| `GET /api/services` | JSON list: `id`, `name`, `host`, `addresses`, `port`, `source` (`mdns`/`static`), `online`, `version`, `has_rtsp`, `rtsp_url`, `rtsp_url_ip`, `first_seen`, `last_seen`, `last_frame_at`, `image` |
| `GET /api/events` | SSE: `snapshot` (`{now, services}`) first, then `added`, `removed`, `online`, `offline`, `updated` (the service) and `frame` (`{id, path, at}`) |
| `GET /s/<id>/sse` | That desktop's frame stream in snoopy's format (`data: /s/<id>/images/<file>.jpg`), from the hub's single upstream connection |
| `GET /s/<id>/images/<file>.jpg` | A frame (the newest from memory, older ones fetched from the desktop) |
| `GET /s/<id>/latest.jpg` | The newest frame the hub has seen (or the desktop's current picture) |
| `GET /healthz` | `ok` |
| `POST /mcp` | [MCP](#the-past-of-all-screens-mcp), with its own token; only if that is set |
| `GET /archive/download` | A video, with the address that `get_video` gave out |

Every endpoint but the last two, including `/healthz`, requires the Basic
credentials when they are set. This API may change before 1.0.

## Firewall

| From | To | Port | Why |
| --- | --- | --- | --- |
| Viewers | Hub | 443/tcp (and 80/tcp for the redirect) | The web app |
| Hub | Desktops | 8000/tcp | Frames, health checks, archives |
| Hub, desktops | Multicast 224.0.0.251 / ff02::fb | 5353/udp | mDNS |
| Viewers | Desktops | 8555/tcp | RTSP links (only if used) |

For example with firewalld on the hub `sudo firewall-cmd --permanent
--add-service=https --add-service=http --add-service=mdns`, and on a desktop
`sudo firewall-cmd --permanent --add-rich-rule='rule family=ipv4 source
address=<hub-ip>/32 port port=8000 protocol=tcp accept'` (then
`--reload`).

## Security and privacy

- Treat the hub as sensitive as all the screens together: set credentials
  (or SSO in front), keep it on the LAN, and prefer a trusted certificate so
  browsers can detect interception.
- Basic credentials are compared in constant time; the password is never
  logged. Use HTTPS (the default): over plain HTTP they travel in clear text.
- The hub only connects to addresses it discovered or was configured with;
  requests name a service by id, never a host, and image names are checked
  strictly, so it cannot be used to reach other hosts. It does not follow
  redirects from desktops.
- Instance names, host names and TXT records come from the network and are
  treated as untrusted: escaped in HTML and JSON, never used in ids as is.
  Anyone on the LAN can advertise a `_snoopy._tcp` service; a fake one shows
  up as an extra tile but cannot affect the others.
- Pages send a strict Content-Security-Policy (only the hub's own scripts,
  styles and images; no framing), `X-Content-Type-Options: nosniff` and
  `Referrer-Policy: no-referrer`, and load nothing from other sites.
- The MCP server has a token of its own, which opens nothing else, and the web
  app's user name and password do not open it: who may watch the screens now
  cannot look back. It only reads. The hub signs in to the desktops' archives with
  HTTP Digest, so that their tokens do not cross the network; the pictures do, unencrypted.
- snoopy-camera serves its pictures only after a Digest sign-in: the password
  does not cross the network, the pictures do, unencrypted. With a `*` sign-in
  any device that advertises itself as a desktop can ask the hub to sign in
  and try to guess the password from the answer, so use long random
  passwords, or name the desktops. The same goes for a `*` archive token, which
  cannot be guessed if it is random. But such a device, or one that takes a
  desktop's name, can show an assistant any pictures it likes.

## Troubleshooting

- **No desktops appear.** `avahi-browse -rt _snoopy._tcp` on the hub host
  should list them. If not: check that `snoopy-camera.service` is enabled and
  running on the desktop with `SNOOPY_CAMERA_DISCOVERY` on, Avahi on both
  sides, mDNS allowed by the firewalls, and that they share a network segment.
  The hub logs `mDNS discovery unavailable` when it cannot talk to
  avahi-daemon.
- **A desktop is listed but offline.** The hub probes
  `http://<address>:8000/images/waiting.jpg`; try `curl --digest -u USER` from
  the hub host. Withdrawn mDNS entries stay listed as offline for an hour.
  A desktop is also offline while its entry in
  `SNOOPY_HUB_CAMERA_LOGINS` is missing or wrong: its log says that a sign-in
  was refused.
- **Binding port 443 fails** (`permission denied`) when started outside the
  unit: the unit grants `CAP_NET_BIND_SERVICE`; elsewhere use
  `-https-port 8443` or run it through the unit.
- **Browser warning.** Expected with the self-signed certificate; see
  [TLS](#tls).
- **Wall or tiles stop updating behind a proxy.** Turn off response buffering
  for the event streams (see [Reverse proxy](#tls)).
