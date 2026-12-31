# snoopy-camera

`snoopy-camera` presents a desktop's screen to a video recorder as if it were
a network camera. The recorder finds an ONVIF device with one H.264 stream
and motion events, so it can show the screen next to the real cameras, record
it, and mark when someone was using the computer. It is made for UniFi
Protect, which accepts third-party cameras only over ONVIF.

> [!WARNING]
> Whoever can sign in to this camera, or to the video recorder, can watch the
> screen. Tell the people who use the computer that it is recorded, use a
> different password on every computer and open the two ports only to the
> video recorder.

## How it works

The [recorder](../README.md) (`snoopy.service`) runs in each user's desktop
session and is the only part that can see the screen. `snoopy-camera` is a
system service that runs from boot. While it is running, the recorder sends
it one picture a second over a local socket. On a still screen the picture can
be about half a minute behind, because GNOME writes the recording in batches.

The camera asks the kernel which user is sending and systemd-logind whose
session is on the screen, and shows only that user's pictures. Otherwise the
picture says why there is nothing to see:

| Picture | Meaning |
| --- | --- |
| *Nobody is logged in* | The login screen, or a text console |
| *Locked* | The session on the screen is locked |
| *Waiting for the screen* | Someone has just logged in or unlocked the screen and their recorder has not sent a picture yet |
| *Snoopy isn't recording* | Someone is using the computer but their recorder is not running, or has sent no picture for three minutes (`SNOOPY_CAMERA_STALE_AFTER`) |
| *Can't tell who is logged in* | systemd-logind did not answer |

The name and the time are printed on every picture, so a frozen one is easy
to recognise.

## Install and enable

The snoopy packages install the camera but do not enable it. It needs
`ffmpeg` with an H.264 encoder: `libx264`, or `libopenh264` as in Fedora's
`ffmpeg-free` (with Cisco's `openh264` package).

```bash
sudo install -m 0600 /usr/share/doc/snoopy/camera.conf.example /etc/snoopy/camera.conf
sudoedit /etc/snoopy/camera.conf      # set SNOOPY_CAMERA_USER and SNOOPY_CAMERA_PASSWORD
sudo systemctl enable --now snoopy-camera.service
journalctl -u snoopy-camera.service -f
```

The recorder has to be enabled for the users as well. It needs no setting:
it looks for the camera's socket by itself.

### Firewall

Open these to the video recorder's address only. With firewalld, for a
recorder at 192.0.2.10:

```bash
for port in 8000 8555; do
  sudo firewall-cmd --permanent --add-rich-rule="rule family=ipv4 source address=192.0.2.10 port port=$port protocol=tcp accept"
done
sudo firewall-cmd --reload
```

| Port | For |
| --- | --- |
| 8000/tcp | ONVIF (`SNOOPY_CAMERA_ONVIF_PORT`) |
| 8555/tcp | RTSP (`SNOOPY_CAMERA_RTSP_PORT`); the video goes over the same connection |
| 3702/udp | ONVIF discovery, only useful on the same network |

## Adopt it in UniFi Protect

1. In Protect, turn on the discovery of third-party cameras.
2. If the computer is on the same network as Protect it is offered as
   *Snoopy* followed by its name. On another network, add it by address,
   with the ONVIF port: `192.0.2.20:8000`.
3. Sign in with the user name and password from `camera.conf`.

Protect reads the camera's size, frame rate and ability to report motion when
it adopts it. After changing `SNOOPY_CAMERA_SIZE` or `SNOOPY_CAMERA_FPS`,
remove the camera there and adopt it again.

The computer's clock has to be right (within five minutes) or the sign-in is
refused. Fedora and Ubuntu keep it right by default.

## Configuration

Flag, then environment, then default. systemd reads the environment from
`/etc/snoopy/camera.conf`.

| Flag | Environment | Default | |
| --- | --- | --- | --- |
| `-user` | `SNOOPY_CAMERA_USER` | | User name the video recorder signs in with; required |
| `-password` | `SNOOPY_CAMERA_PASSWORD` | | Its password; required, never logged or shown by `-help` |
| `-name` | `SNOOPY_CAMERA_NAME` | host name | Camera name, also printed on the picture |
| `-addr` | `SNOOPY_CAMERA_ADDR` | `0.0.0.0` | Bind address for ONVIF and RTSP |
| `-onvif-port` | `SNOOPY_CAMERA_ONVIF_PORT` | `8000` | ONVIF port |
| `-rtsp-port` | `SNOOPY_CAMERA_RTSP_PORT` | `8555` | RTSP port |
| `-discovery` | `SNOOPY_CAMERA_DISCOVERY` | `true` | Answer ONVIF discovery |
| `-size` | `SNOOPY_CAMERA_SIZE` | `1920x1080` | Picture size; the screen is scaled to fit |
| `-fps` | `SNOOPY_CAMERA_FPS` | `5` | Frames per second (the screen itself is updated once a second) |
| `-motion-percent` | `SNOOPY_CAMERA_MOTION_PERCENT` | `0.1` | Share of the screen that has to change to count as motion |
| `-motion-hold` | `SNOOPY_CAMERA_MOTION_HOLD` | `30s` | How long motion lasts after the last change |
| `-stale-after` | `SNOOPY_CAMERA_STALE_AFTER` | `3m` | When to say that Snoopy isn't recording, if the recorder runs but sends nothing |
| `-mac` | `SNOOPY_CAMERA_MAC` | the interface's | MAC address to report; set it on a computer that changes between wired and wireless |
| `-socket` | `SNOOPY_CAMERA_SOCKET` | `/run/snoopy-camera/frames.sock` | Where the recorder sends pictures |

## Security

- There is no anonymous access: without a user name and password the service
  does not start. RTSP and stills accept HTTP Digest only, ONVIF requests
  Digest or a WS-UsernameToken digest, so the password itself never crosses
  the network. As with other cameras, the video is not encrypted.
- What ONVIF lets anyone ask before signing in is answered: the clock, the
  host name and the list of services.
- The camera cannot be changed over the network, only through `camera.conf`.
- Users cannot read `camera.conf` (mode 0600) or stop the service. They can
  stop their own recorder or send their own pictures instead: the first shows
  as *Snoopy isn't recording*. To enforce recording, see
  [attestation.md](attestation.md).
- The service runs as an unprivileged dynamic user in a systemd sandbox.

## Troubleshooting

| Problem | Look at |
| --- | --- |
| Protect does not find it | Different network: add it by address and port. Firewall: 8000/tcp and 8555/tcp |
| The sign-in is refused | `journalctl -u snoopy-camera` says so, and says if the clocks differ |
| Protect shows no motion | Protect decides that at adoption: remove the camera and adopt it again |
| *Snoopy isn't recording* while someone is logged in | `journalctl --user -u snoopy` as that user |
| The service stops with status 2 | A setting is missing or wrong; the log names it |
| `ffmpeg has no usable H.264 encoder` | Fedora: `sudo dnf install openh264`; or an ffmpeg with `libx264` |

To check it without a video recorder:

```bash
ffplay -rtsp_transport tcp 'rtsp://USER:PASSWORD@HOST:8555/main'
curl --digest -u USER -o screen.jpg http://HOST:8000/onvif/snapshot.jpg
```
