# snoopy-camera

`snoopy-camera` presents a desktop's screen to a video recorder as if it were
a network camera. The recorder finds an ONVIF device with one H.264 stream
and motion events, so it can show the screen next to the real cameras, record
it, and mark when someone was using the computer. It is made for UniFi
Protect, which accepts third-party cameras only over ONVIF. It is also how
[snoopy-hub](hub.md) and players such as [VLC](#watch-in-vlc) get the screen:
Snoopy's recorder has no network port of its own.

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
session is on the screen, and shows only that user's pictures. Several people
can be logged in, each with their own recorder: all of them record, and the
camera shows the one whose session is on the screen, or *Locked* if that
session is locked. After switching users it waits for a new picture from the
other recorder. Otherwise the
picture says why there is nothing to see:

| Picture | Meaning |
| --- | --- |
| *Nobody is logged in*, with the [dashboard](#when-nobody-is-using-it) | The login screen, or a text console |
| *Locked*, with the dashboard | The session on the screen is locked |
| *Waiting for the screen* | Someone has just logged in or unlocked the screen and their recorder has not sent a picture yet |
| *Snoopy isn't recording* | Someone is using the computer but their recorder is not running, or has sent no picture for three minutes (`SNOOPY_CAMERA_STALE_AFTER`) |
| *Can't tell who is logged in* | systemd-logind did not answer |

The name and the time are printed on every picture, so a frozen one is easy
to recognise.

### When nobody is using it

While the screen is locked or nobody is logged in, the camera shows how the
computer is doing: uptime, temperature, processor, memory, disk, network
traffic and who used it last. `SNOOPY_CAMERA_IDLE_PANELS` chooses what is
shown and in which order, and `SNOOPY_CAMERA_IDLE_TEXT` adds a line of your
own. The dashboard is updated every five seconds and never counts as motion:
motion ends the moment the screen is locked.

### Saved video

The service also saves what the camera shows while someone is using the
computer, as MP4 files in `/var/lib/snoopy-camera/video`. Only root can open
that directory, so the user can neither watch nor delete them. A file covers
at most half an hour of one person's session and is named after its start:

```bash
sudo ls /var/lib/snoopy-camera/video/
# 2027-03-05_16-02-11_alex.mp4
sudo cp /var/lib/snoopy-camera/video/2027-03-05_16-02-11_alex.mp4 /tmp/ && sudo chown "$USER" /tmp/*_alex.mp4
```

Files are deleted after 30 days, and the oldest first when less than 10 GB
are free. They hold the camera's picture: one new picture a second, with the
name and time on it, not the full motion of the user's own recordings.

GNOME can only record into a file of the user's, which the recorder needs to
get its pictures. To have those deleted once they are saved here, set
`SNOOPY_KEEP_RECORDINGS=0` in the recorder's settings
(`/etc/snoopy/snoopy.conf`). The recorder then deletes each recording when the
next one has started and the service has reported all of it as saved, apart
from up to a minute at either end. It keeps a recording if the camera was not
running, the disk was full or the picture did not arrive, and never touches
recordings from before it started.

## Activity classification

The camera can work out roughly what the screen is being used for, and count
it in its [metrics](telemetry.md#camera). This is **off by default**, and
everything happens on the computer itself: no picture, and no description of
one, is sent anywhere or written to the log.

| Activity | The screen shows |
| --- | --- |
| `gaming` | A game |
| `terminal` | A terminal |
| `web_browsing` | A web browser |
| `software_development` | A code editor or IDE |
| `office_productivity` | A document, spreadsheet, presentation, calendar or e-mail |
| `video_playback` | A film or video |
| `messaging` | A chat |
| `desktop` | No application in use: the wallpaper, or a file manager |
| `unknown` | Something else, or nothing that the model is sure about |

Every five seconds the camera compares the picture that it shows with
descriptions of these activities, using an image model of the CLIP family. If
none fits well, or two fit about equally well, the answer is `unknown`. While
the screen is locked or there is no picture, nothing is classified. If the
screen has not changed (apart from something as small as the clock), the last
answer is counted again without running the model, so the counter's share of an
activity is its share of the time.

Expect mistakes. Nobody trained the model on screens: it knows what its authors
found on the web. It sees only the middle of a wide screen, reduced to about
256 pixels square, so it recognises the look of an application, not what it
says. It confuses a chat, a mail program and a web page that look alike, and a
browser showing a video can be either. Use it for a trend over hours, never as
proof of what someone did.

### Turn it on

1. **Get a model.** None is included, because of the licences: see below. Put
   a model directory (`model.json` and the image encoder) in
   `/usr/local/share/snoopy/activity`, owned by root and readable by everyone.
2. Set `SNOOPY_CAMERA_ACTIVITY=1` in `/etc/snoopy/camera.conf`, and a
   [collector](telemetry.md#turn-it-on) for the metrics.
3. `sudo systemctl restart snoopy-camera.service`. The log says
   `classifying the screen every 5s with ...`, or why it does not.

Without the model or the library, or if they do not work, the log has one
warning and the camera works as usual.

### Models and their licences

Any CLIP-family model with an image encoder in ONNX format will do. Read its
licence first; you are the one who uses it.

| Model | Licence | |
| --- | --- | --- |
| MobileCLIP2-S0 (Apple) | [Apple ML Research Model](https://huggingface.co/apple/MobileCLIP2-S0/blob/main/LICENSE) | Only for "non-commercial scientific research and academic development activities"; explicitly not for "product development or use in any commercial product or service". Running this camera at home is not research, so Snoopy neither includes nor downloads it |
| [TinyCLIP ViT-40M/32](https://huggingface.co/wkcn/TinyCLIP-ViT-40M-32-Text-19M-LAION400M) (Microsoft) | MIT | Tested, 159 MB. Terminals and dark code editors look alike to it |
| [CLIP ViT-B/32](https://github.com/openai/CLIP) (OpenAI) | MIT | Tested, 352 MB, the most accurate. Its [model card](https://github.com/openai/CLIP/blob/main/model-card.md) calls any deployed use, and surveillance in particular, out of scope |

The model directory is made once, on any computer with Go, gcc and the model's
image and text encoders, from a checkout of Snoopy:

```bash
cd server
go run -tags onnx ./internal/camera/activity/cmd/gen-embeddings \
  -library /usr/lib/snoopy/libonnxruntime.so \
  -image vision_model.onnx -text text_model.onnx \
  -preprocessor preprocessor_config.json -vocab vocab.json -merges merges.txt \
  -name 'TinyCLIP ViT-40M/32' -license MIT -logit-scale 50 -out activity
sudo cp -r activity /usr/local/share/snoopy/
```

The files have these names in the ONNX exports on Hugging Face. Where one file
holds both encoders (`model.onnx`), take them apart with
`onnx.utils.extract_model`: from `pixel_values` to `image_embeds`, and from
`input_ids` and `attention_mask` to `text_embeds`. The logit scale is part of
the model: 50 for TinyCLIP, 100 for most others.

`model.json` holds the image encoder's checksum and what the descriptions mean
to this model; the text encoder is not needed afterwards.

### The library

The packages install Microsoft's [ONNX Runtime](https://onnxruntime.ai) 1.28.0
(MIT licence, `/usr/share/licenses/snoopy/onnxruntime/`) as
`/usr/lib/snoopy/libonnxruntime.so`. It is loaded only if classification is on.
Microsoft's Linux builds from 1.29 on report usage to Microsoft unless told not
to; 1.28.0 has no code for that. The camera also sets
`ORT_DISABLE_TELEMETRY=1`, in case you configure another library.

From the tarball, install `onnxruntime/libonnxruntime.so` there yourself. A
`snoopy-camera` that you build without `-tags onnx` cannot classify, and says
so if it is asked to.

### What it costs

Measured on one 2.1 GHz Xeon (Sapphire Rapids) core, with a 1920x1080 picture:

| Model | Processor time for each classification | Average at `5s` | Memory |
| --- | --- | --- | --- |
| TinyCLIP ViT-40M/32 | 0.05 s | 1% of one core | 260 MB more |
| CLIP ViT-B/32 | 0.1 s | 2% of one core | 480 MB more |

Of that, 5 ms prepare the picture. On a processor with 20 threads, 1% of one
core is 0.05% of the whole. The camera without it takes about 5% of a core,
mostly for the video. The model runs in one thread and never keeps one busy
while it waits. If a classification takes longer than the interval, samples are
skipped, not queued. A still or locked screen costs next to nothing, but the
memory stays in use.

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
| 8000/tcp | ONVIF and snoopy-hub (`SNOOPY_CAMERA_ONVIF_PORT`); open it to the hub too |
| 8555/tcp | RTSP (`SNOOPY_CAMERA_RTSP_PORT`); the video goes over the same connection |
| 3702/udp | ONVIF discovery, only useful on the same network |

## Show it in snoopy-hub

[snoopy-hub](hub.md) reads the same picture, dashboard included, from port
8000. It finds the camera over mDNS (with Avahi running on the computer) and
signs in with what you put in `SNOOPY_HUB_CAMERA_LOGINS`.

What the hub reads, with HTTP Digest sign-in (this may change before 1.0):

| Endpoint | Description |
| --- | --- |
| `GET /sse/image` | Server-Sent Events; each event's `data` is the path of the newest picture, `/images/<number>.jpg`, every 2 seconds |
| `GET /images/<number>.jpg` | That picture, for about 10 seconds |
| `GET /images/waiting.jpg` | The newest picture |

The mDNS record for the hub (`_snoopy._tcp`) has the TXT records `ver=<version>`,
`proto=http`, `path=/`, `sse=/sse/image`, `camera=1`, `auth=digest` and
`rtsp=<port>`.

## Watch in VLC

On the same network, VLC lists the camera by its name under **Local Network**
in the playlist: *Zeroconf network services* on Linux, *mDNS Network Discovery*
elsewhere. On another network, open `rtsp://HOST:8555/` (**Media → Open Network
Stream**). Either way, enter the user name and password from `camera.conf` when
VLC asks. The video is H.264 over TCP, and the viewer's address needs access to
8555/tcp.

For the list, Avahi has to run on the computer. The camera announces
`_rtsp._tcp` with the TXT record `path=/`; any path works, also none. It does
not if `SNOOPY_CAMERA_DISCOVERY` is off or `SNOOPY_CAMERA_ADDR` is a loopback
address. To see the record: `avahi-browse -rt _rtsp._tcp`.

## Adopt it in UniFi Protect

1. In Protect, turn on the discovery of third-party cameras.
2. If the computer is on the same network as Protect it is offered
   for adoption. On another network, add it by address, with the ONVIF port:
   `192.0.2.20:8000`.
3. Sign in with the user name and password from `camera.conf`.

The model is *Camera* on every computer, and the firmware version is
snoopy-camera's: the release, such as `0.7.0`, or `dev-` and the git revision
for a build from a checkout. `SNOOPY_CAMERA_NAME` is the camera's name, not its
model.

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
| `-discovery` | `SNOOPY_CAMERA_DISCOVERY` | `true` | Let video recorders (ONVIF) and snoopy-hub and VLC (mDNS) find the camera |
| `-size` | `SNOOPY_CAMERA_SIZE` | `1920x1080` | Picture size; the screen is scaled to fit |
| `-fps` | `SNOOPY_CAMERA_FPS` | `5` | Frames per second (the screen itself is updated once a second) |
| `-motion-percent` | `SNOOPY_CAMERA_MOTION_PERCENT` | `0.1` | Share of the screen that has to change to count as motion |
| `-motion-hold` | `SNOOPY_CAMERA_MOTION_HOLD` | `30s` | How long motion lasts after the last change |
| `-idle-panels` | `SNOOPY_CAMERA_IDLE_PANELS` | all | What to show while nobody is using the computer: `uptime`, `temperature`, `cpu`, `memory`, `disk`, `network`, `users`, in this order; `none` for only the reason |
| `-idle-text` | `SNOOPY_CAMERA_IDLE_TEXT` | | A line of your own on that picture |
| `-video` | `SNOOPY_CAMERA_VIDEO` | `true` | Save the video |
| `-video-dir` | `SNOOPY_CAMERA_VIDEO_DIR` | `/var/lib/snoopy-camera/video` | Where; the systemd sandbox allows only `/var/lib/snoopy-camera` unless you add a `ReadWritePaths=` drop-in |
| `-video-segment` | `SNOOPY_CAMERA_VIDEO_SEGMENT` | `30m` | Length of one file |
| `-video-days` | `SNOOPY_CAMERA_VIDEO_DAYS` | `30` | Delete video after this many days; `0` never does |
| `-video-free-gb` | `SNOOPY_CAMERA_VIDEO_FREE_GB` | `10` | Gigabytes to leave free: the oldest video goes first, and saving stops if that is not enough |
| `-stale-after` | `SNOOPY_CAMERA_STALE_AFTER` | `3m` | When to say that Snoopy isn't recording, if the recorder runs but sends nothing |
| `-mac` | `SNOOPY_CAMERA_MAC` | the interface's | MAC address to report; set it on a computer that changes between wired and wireless |
| `-socket` | `SNOOPY_CAMERA_SOCKET` | `/run/snoopy-camera/frames.sock` | Where the recorder sends pictures |
| `-activity` | `SNOOPY_CAMERA_ACTIVITY` | `false` | [Classify](#activity-classification) what is on the screen |
| `-activity-interval` | `SNOOPY_CAMERA_ACTIVITY_INTERVAL` | `5s` | How often; at least `1s` |
| `-activity-model` | `SNOOPY_CAMERA_ACTIVITY_MODEL` | `/usr/local/share/snoopy/activity` | Directory with the model |
| `-activity-library` | `SNOOPY_CAMERA_ACTIVITY_LIBRARY` | `/usr/lib/snoopy/libonnxruntime.so` | ONNX Runtime, as installed by the packages |
| `-activity-threshold` | `SNOOPY_CAMERA_ACTIVITY_THRESHOLD` | `0.6` | Least probability (0-1) of an activity |
| `-activity-margin` | `SNOOPY_CAMERA_ACTIVITY_MARGIN` | `0.3` | Least distance (0-1) to the second most probable one |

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
- [Activity classification](#activity-classification) is off unless you turn it
  on. What someone does on their computer is personal: tell them, and mind who
  can see the metrics.

## Troubleshooting

| Problem | Look at |
| --- | --- |
| Protect does not find it | Different network: add it by address and port. Firewall: 8000/tcp and 8555/tcp |
| Nothing in the journal | With [telemetry](telemetry.md#where-the-logs-are) on, the logs below are in your log backend |
| The sign-in is refused | `journalctl -u snoopy-camera` says so, and says if the clocks differ |
| Protect shows no motion | Protect decides that at adoption: remove the camera and adopt it again |
| *Snoopy isn't recording* while someone is logged in | `journalctl --user -u snoopy` as that user |
| The service stops with status 2 | A setting is missing or wrong; the log names it |
| `ffmpeg has no usable H.264 encoder` | Fedora: `sudo dnf install openh264`; or an ffmpeg with `libx264` |
| `activity classification is off` | The rest of the line says why: usually there is no model in `SNOOPY_CAMERA_ACTIVITY_MODEL` |

To check it without a video recorder:

```bash
ffplay -rtsp_transport tcp 'rtsp://USER:PASSWORD@HOST:8555/main'
curl --digest -u USER -o screen.jpg http://HOST:8000/onvif/snapshot.jpg
```
