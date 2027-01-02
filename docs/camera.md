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

#### The time of day in a video

The name of a file is the computer's local time, so an hour that happens twice
when the clocks go back is ambiguous there. What is in the file is not:

- The header (`mvhd`, `tkhd` and `mdhd`) has the time of the first picture in
  UTC, to the second. Players and `ffprobe` show it as `creation_time`.
- In front of every fragment, which is about two seconds of video that starts
  with a keyframe, a `prft` box (ISO/IEC 14496-12, *producer reference time*)
  says when its first picture left the encoder, in UTC to the microsecond.
  A picture's time of day is that of its fragment plus the media time
  between them. Counting from the header is right only as long as the computer did
  not sleep and its clock was not set.

The screen in the picture is up to a second or two older than that, and on a
still screen up to half a minute. Files from version 0.9.0 and before have neither:
there, count from the time in the name. If two files of a person start in the
same second, the second one is called `..._alex~2.mp4`.

### Saved frames

If [activity classification](#activity-classification) is on, the camera also
saves each picture of the screen that it classifies, as a JPEG, so that you can
look at it, or have it classified again, later. **What it was classified as is not
saved**, neither in the file nor anywhere else; the [metrics](telemetry.md#camera)
only count.

```text
/var/lib/snoopy-camera/frames/2027-03-05/16-02-11.250Z_alex.jpg
```

- Directory and name are the time in **UTC** (that is the `Z`), unlike those of
  the videos, so that they sort by time all year.
- A screen that has not changed since the last one is not saved again, and
  nothing is while the screen is locked or nobody is logged in. If a remote model
  failed and later answers for a screen that is still the same, it is saved twice.
- The picture is the one that was sent to the remote model. The local model only
  looks at a small square, so there it is the whole screen in the same size: at
  most 1280x720 (`SNOOPY_CAMERA_ACTIVITY_REMOTE_SIZE`).
- The EXIF data has `DateTimeOriginal`, `OffsetTimeOriginal` (always `+00:00`) and
  `SubSecTimeOriginal`, `Software` (the camera's version), `HostComputer`,
  `ImageDescription` and, in `UserComment`, the user and the computer. The time is
  when the recorder sent the picture. What is sent to a remote model has no EXIF data.
- A 1280x720 picture takes about 50 to 200 kB. At the worst, a screen that
  changes all day at one picture every five seconds, that is 1 to 3 GB a day;
  usually it is far less. They are deleted after 30 days
  (`SNOOPY_CAMERA_FRAMES_DAYS`). When the disk has less free than
  `SNOOPY_CAMERA_VIDEO_FREE_GB`, the frames from before the oldest video go
  first, then video and frames together, oldest first.
- Only root and the service can open the directory. Turn it off with
  `SNOOPY_CAMERA_FRAMES=0`; frames that are already there are still deleted when
  they are old enough.

## The archive

What the camera has saved, [video](#saved-video) and [frames](#saved-frames), can be
fetched by date and time over HTTP, for a program that analyses it: *the video
from 16:00 to 16:10*, or *the picture at 16:05*. That is off until you set a
token for it in `/etc/snoopy/camera.conf`:

```bash
echo "SNOOPY_CAMERA_ARCHIVE_TOKEN=$(openssl rand -hex 32)" | sudo tee -a /etc/snoopy/camera.conf >/dev/null
sudo systemctl restart snoopy-camera.service
```

> [!WARNING]
> The live picture shows what is on the screen now. The archive shows
> **everything that was on it, for as long as it is kept: 30 days** of somebody's
> messages, mail and bank account, and lets a program search it. Tell the people who use the
> computer. Give the token only to what needs it, use a different one on every
> computer, and keep less if less will do (`SNOOPY_CAMERA_VIDEO_DAYS`,
> `SNOOPY_CAMERA_FRAMES_DAYS`).

The token opens the archive and nothing else. The camera's own user name and
password do not open it, so a video recorder that may watch the screen cannot look back.
Without a token these pages do not exist. Everything is read-only.

### Sign in

| | |
| --- | --- |
| HTTP Digest | User name `archive`, and the token as the password. The token does not cross the network. Use this if you can |
| `Authorization: Bearer TOKEN` | For clients that cannot do that. **The camera has no TLS: whoever can read the network can read the token**, and then the archive. Use it only on the same computer, or through SSH or a VPN |

Either way the pictures themselves are not encrypted on the way, like the live video.

### Ask for it

The address is that of the ONVIF port, such as `http://192.0.2.20:8000`. Times are
RFC 3339 and need a time zone: `2027-03-05T16:02:00Z`, or `2027-03-05T17:02:00+01:00`.
`from` is included and `to` is not. `user` is optional and limits the answer to one person's
sessions. Answers are always in UTC.

| Endpoint | Answer |
| --- | --- |
| `GET /archive/segments?from=&to=&user=` | The video files that have something from that time, at most 1000, from at most 31 days: `{"segments": [{"id", "user", "start", "end", "bytes"}], "next"}` |
| `GET /archive/video?from=&to=&user=` | One MP4 file with the video from that time, at most an hour (`SNOOPY_CAMERA_ARCHIVE_MAX_CLIP`). `HEAD` says only what it would be |
| `GET /archive/frames?from=&to=&user=&limit=` | The saved frames, `limit` of them (100, at most 1000): `{"frames": [{"id", "user", "time", "bytes"}], "next"}` |
| `GET /archive/frame?at=&user=&within=` | The newest frame (JPEG) from `at` or before, but not more than `within` (`5m`, at most `24h`) before. `X-Snoopy-Time` has its time |
| `GET /archive/classification?at=&user=&within=` | What the [model](#activity-classification) makes of that frame now: `{"user", "time", "activities": ["web_browsing"], "source": "local"}`. `activities` has two if two [share the screen](#activity-classification) |

`next`, if there is one, is the `from` to go on with. An error is
`{"error": "..."}`; 404 means that nothing was saved from that time.

```bash
camera=http://192.0.2.20:8000
curl --digest -u archive -G "$camera/archive/video" -D - -o clip.mp4 \
  --data-urlencode from=2027-03-05T16:00:00Z --data-urlencode to=2027-03-05T16:10:00Z
```

**Video.** It is cut without being encoded again, so it can only start with a keyframe: at
most two seconds before `from`. What it really covers is in `X-Snoopy-Start` and
`X-Snoopy-End`, and a picture at media time *t* was on the camera at
`X-Snoopy-Start` + *t*. It runs on from one saved file to the next. It ends early,
and `X-Snoopy-Next` says where to go on, where

- nothing was saved for more than five seconds: the screen was locked, nobody was
  logged in, or the computer was off (a shorter gap shows the last picture for longer),
- another person's session begins,
- the picture has another size or other encoder settings, or
- the clock was set back by more than five seconds.

If a span begins in such a gap, the video begins after it. The last few seconds are not there
yet: the camera writes two seconds at a time.

**Frames** are only as dense as classification made them: at most one every
five seconds, and none while the screen stays the same. If there is none from
just before the time you want, an older one may still be right (`within`), or use the video.

**Classification** is done when you ask, with the model that the camera uses anyway,
and is neither saved nor counted in the metrics of what the screen shows. With
`SNOOPY_CAMERA_ACTIVITY=remote` **the frame is sent to the remote model again**, and
costs money; if that fails, the local model answers. At most ten a minute are
answered (`SNOOPY_CAMERA_ARCHIVE_CLASSIFY_LIMIT`; `0` refuses them).

At most two videos are sent at a time; a third client gets status 503 and
`Retry-After`. Each request is logged with the time that was asked for. The
local log, if that is where [logs go](telemetry.md#where-the-logs-are), also says from
which address and for whose screen.

### For AI assistants: MCP

With the token set, the camera is also a [Model Context Protocol](https://modelcontextprotocol.io/)
server, at `/mcp` on the same port (Streamable HTTP, without sessions). An assistant can
then answer *what was on the screen at four o'clock?* Its tools only read:

| Tool | Arguments | Answer |
| --- | --- | --- |
| `list_segments` | `from`, `to`, `user?` | The saved video files: when the computer was in use, and by whom |
| `list_frames` | `from`, `to`, `user?`, `limit?` | The times of the saved frames |
| `get_frame` | `at`, `user?`, `within?` | The frame as a picture, and its time |
| `classify_frame` | `at`, `user?`, `within?` | What the camera's model makes of that frame: one activity, or two that share the screen |
| `get_video` | `from`, `to`, `user?`, `embed?` | An address to download the video from, what it covers and its size. With `embed`, a video of less than 1 MB is in the answer too |

Times and limits are those of the HTTP endpoints. The address from `get_video` works
without signing in, because assistants usually cannot do that: for ten minutes, and
only for that one video. Whoever gets to see the address in that time can watch it.
It is void when the camera restarts.

The server takes only `Authorization: Bearer TOKEN`, and the camera has no TLS. So
do not send it across a network: connect through SSH, or use
[snoopy-hub](hub.md#the-past-of-all-screens-mcp), which has TLS and asks all your
cameras. Through SSH:

```bash
ssh -N -L 8000:127.0.0.1:8000 desk.example &
claude mcp add --transport http desk http://127.0.0.1:8000/mcp --header "Authorization: Bearer $TOKEN"
```

> [!CAUTION]
> What an assistant looks at goes to whoever runs its model. With these tools, that is
> pictures of somebody's screen. Text on the screen, such as a web page, can also try to
> give the assistant instructions; do not connect these tools to one that may act on
> its own with other tools.

## Activity classification

The camera can work out roughly what the screen is being used for, and count
it in its [metrics](telemetry.md#camera). There are three levels. Which one is
right is for you to decide; the camera never goes to the next one by itself:

| `SNOOPY_CAMERA_ACTIVITY` | Who looks at the screen | Pictures leave the computer |
| --- | --- | --- |
| `off` (the default) | Nobody | No |
| `local` | A [small model](#the-model) on this computer | No |
| `remote` | A large model [somewhere else](#use-a-remote-model), and the local one if that fails | **Yes: the whole screen** |

Start with `local` if a trend is all you need. `remote` uses a model that can
also read what is on the screen, but it costs money, and whoever runs it gets to
see everything that the person at the computer sees.
No picture, and no description of one, is ever written to the log. The pictures
that are classified are [saved on the computer](#saved-frames) where only root can
see them, without the answer, unless you turn that off. `1`, `true`
and `yes` mean `local`, and `0`, `false` and `no` mean `off`, as in version 0.7.0.

| Activity | The screen shows |
| --- | --- |
| `gaming` | A game |
| `terminal` | A terminal. For the remote model, only one that shows no code: commands and their output, logs, system tools |
| `web_browsing` | A web browser |
| `software_development` | A code editor or IDE. For the remote model, source code, a diff or a coding assistant in any window, also in a terminal |
| `office_productivity` | A document, spreadsheet, presentation, calendar or e-mail |
| `video_playback` | A film or video |
| `messaging` | A chat |
| `desktop` | No application in use: the wallpaper, or a file manager |
| `unknown` | Something else, or nothing that the model is sure about |

Every five seconds the camera looks at the picture that it shows. The local
model compares it with
descriptions of these activities, using an image model of the CLIP family. If
none fits well, or two fit about equally well, the answer is `unknown`. While
the screen is locked or there is no picture, nothing is classified. If the
screen has not changed (apart from something as small as the clock), the last
answer is counted again without asking a model, so the counter's share of an
activity is its share of the time.

Every picture counts as 1. The local model always gives one answer. The remote
one can name two activities if two windows lie next to each other, side by side
or one above the other, neither covers the other, and each fills a third of the
screen or more. Then each activity counts as 0.5, and so do the samples that
repeat the answer. Overlap is never a split: if a window lies on top of another,
only the one on top counts, as 1, however much of the other shows around it.
Small overlays make no difference. Two windows with the same activity, such as
two terminals side by side, are one activity and count as 1.

The remote model first writes down two things that it sees: how the windows lie,
and whether a terminal shows code. The camera holds it to them. If the windows
are not side by side, only the first activity counts, even if the model names
two. And if a terminal shows code, `terminal` is counted as
`software_development`, unless the model names that as well.

Two limits of the remote model are known:

- Source code that a terminal merely displays counts as `software_development`
  too. Printing a script with `cat` is enough; nobody has to be working on it.
- A game that is embedded in a web page, with text around it, can be counted as
  `web_browsing` instead of `gaming`.

The two models do not draw the line between `terminal` and
`software_development` in the same place. The local one compares the look of the
screen with fixed descriptions, and still tends to call coding in a terminal
`terminal`. If it stands in for the remote model, its answers count that way.

Expect mistakes. Nobody trained the local model on screens: it knows what its authors
found on the web. It sees only the middle of a wide screen, reduced to 224
pixels square, so it recognises the look of an application, not what it
says. It confuses a chat, a mail program and a web page that look alike, and a
browser showing a video can be either. Use it for a trend over hours, never as
proof of what someone did.

### Turn it on

1. Get the model. It is not in the packages:

   ```bash
   sudo snoopy-camera fetch-model
   ```

2. Set `SNOOPY_CAMERA_ACTIVITY=local` in `/etc/snoopy/camera.conf`, and a
   [collector](telemetry.md#turn-it-on) for the metrics.
3. `sudo systemctl restart snoopy-camera.service`. The log says
   `classifying the screen every 5s with ...`, or why it does not
   ([where the log is](telemetry.md#where-the-logs-are)).

Without the model or the library, or if they do not work, the log has one
warning that names the command to run, and the camera works as usual.

After an upgrade that changes the descriptions of the activities, the model has
to be prepared again. The camera then says so and classifies nothing, rather
than something wrong, until you run `fetch-model` again and restart it.

### Use a remote model

> **This sends pictures of the whole screen to another computer**: messages,
> documents, web pages, bank accounts, whatever is open, up to once every five
> seconds while someone is using the computer. Whoever runs that computer can
> see them, and what happens to them then is up to their terms. Use it only if
> the people whose screen it is know and you may decide that for them.

The camera asks a model through the
[Anthropic Messages API](https://platform.claude.com/docs/en/api/messages), by
default Claude Haiku 5.5. In `/etc/snoopy/camera.conf`:

```bash
SNOOPY_CAMERA_ACTIVITY=remote
SNOOPY_CAMERA_ACTIVITY_REMOTE_KEY=the-key
```

The file holds a secret, so nobody but root may read it. systemd reads it for
the service:

```bash
sudo chown root:root /etc/snoopy/camera.conf
sudo chmod 0600 /etc/snoopy/camera.conf
```

The key has to be a real API credential of a paid provider, such as an API key
from the Anthropic Console. The login of a Claude subscription is not supported,
neither here nor behind a gateway: in a trial with such a gateway, the camera's
requests got HTTP status 429 (`rate_limit_error`).

There is no flag for the key, because other users can see command lines. It is
never logged. Without one, the log has a warning, no picture is sent, and the
local model is used.

[Get the local model](#the-model) too. It takes over when the remote one fails.
Without it the screen counts as `unknown` then, and the log says once, at the
start, that there is nothing to fall back to. Then try it and restart the camera:

```console
$ sudo snoopy-camera activity-test --remote screenshot.png
claude-haiku-5-5 at api.anthropic.com, pictures of at most 1280x720
screenshot.png: web_browsing (2.1s, sent as 1280x720, 2122 input and 29 output tokens)
  layout=single terminal_shows_code=false model=[web_browsing] -> web_browsing
```

(The figures are an example.) Two activities look like
`software_development + gaming`, the more prominent one first. The second line has
what the model said it [sees](#activity-classification), its own names for the
activities (`coding` is `software_development`, and `shell_commands` is
`terminal`), and what the camera made of that. Only this command shows it; the
service never logs it. It uses the settings in `/etc/snoopy/camera.conf`
(`--config` names another file); those in the environment take precedence. If
something is wrong, it shows what the server said, which the service's log does
not. While the camera runs, its log names the host that gets the pictures:
`classifying the screen every 5s with the remote model ...`.

| Setting | |
| --- | --- |
| `SNOOPY_CAMERA_ACTIVITY_REMOTE_KEY` | API key |
| `SNOOPY_CAMERA_ACTIVITY_REMOTE_AUTH_TOKEN` | A bearer token instead, if that is what a gateway calls it. Set only one of the two. Both are sent as `Authorization: Bearer ...`, as Anthropic's library does; a gateway that reads only `x-api-key` does not work |
| `SNOOPY_CAMERA_ACTIVITY_REMOTE_URL` | Base URL, without `/v1` |
| `SNOOPY_CAMERA_ACTIVITY_REMOTE_MODEL` | The model. It has to accept pictures, structured outputs, effort `low` and thinking turned off: Claude Haiku 5.5 does, larger current models do not |
| `SNOOPY_CAMERA_ACTIVITY_REMOTE_SIZE` | The whole screen is scaled down to fit into this, and never up |
| `SNOOPY_CAMERA_ACTIVITY_REMOTE_TIMEOUT` | How long to wait. Samples that are due meanwhile are skipped |
| `SNOOPY_CAMERA_ACTIVITY_REMOTE_CONFIDENCE` | If set, the model has to say how confident it is, and below this (0-1) the screen counts as `unknown`. It is one number for the whole answer, so two activities are both kept or both dropped. Otherwise its own `unknown` is trusted |

#### With your own gateway

The URL can be that of any server that speaks the Anthropic Messages API, such
as an inference gateway on your network. The key is then the one that the
gateway gave this computer, and the real one, [an API credential](#use-a-remote-model)
too, stays there:

```bash
SNOOPY_CAMERA_ACTIVITY_REMOTE_URL=https://gateway.example.com
SNOOPY_CAMERA_ACTIVITY_REMOTE_KEY=key-for-this-computer
```

Use HTTPS. With `http://`, others on the network can see the pictures and the
key, and the log warns about it. If the gateway's certificate comes from your
own authority, add that to the system's trusted ones. The camera does not follow
redirects, and uses `HTTPS_PROXY` and `NO_PROXY` if they are in `camera.conf`.

The camera asks for an answer without thinking and with effort `low`. A gateway
that does not recognise the name of the model, for example an alias of your own,
may drop these settings without an error. The answers are then slower and cost
more, and one that thinks for too long is cut short and not used (`invalid` in
the [metrics](telemetry.md#camera)). `activity-test --remote` shows it: expect
29 to 42 output tokens and an answer in about two seconds. If there are many
more, change the model's configuration in the gateway, so that it knows what the
model supports (in LiteLLM, for example, adaptive thinking).

#### What is sent

One request for each sample: the picture as a JPEG, the list of activities and
what each means, and a fixed question. Nothing in it names the computer or the
user, but the picture can. Anthropic's library adds its own version, the
operating system and the processor type. With [telemetry](telemetry.md) on,
there is also a random `traceparent`, so that a gateway can continue the trace.

Nothing is sent while the screen is locked, while nobody is logged in, while
there is no picture, or while the screen has not changed: then the last answer
counts again. Only if that answer is not from the remote model, because a request
failed, the picture is [sent again](#when-it-fails).

#### When it fails

There is one attempt for each sample. If there is no answer in time, or an
error, a refusal or anything but one or two of the activities, the local model answers
instead. That is only for now: if the screen then stays the same, the remote
model is asked again at a later sample, at least about 15 seconds after the last
request, until it has answered once. An `unknown` from the remote model is an
answer too. After three failures in a row the remote model is left alone for a
minute, then tried once, then left alone for two minutes, and so on up to 15.
The log has one line when that begins and one when it works again. Single
failures are only in the [metrics](telemetry.md#camera)
(`snoopy.camera.activity.remote.requests`). If telemetry exports the logs, both
lines go to the collector and [not to the journal](telemetry.md#where-the-logs-are).

Through a gateway, answers typically took about 2 s (1.8 to 3.9 s) in a first
trial. Now and then one may take longer than the 10 s that the camera waits; the
local model then answers until the next request.

#### What it costs

Claude Haiku 5.5 costs 0.10 US dollars for a million input tokens and 0.50 for
a million output tokens
([prices](https://platform.claude.com/docs/en/about-claude/pricing), December
2026). These are list prices: a gateway or another provider may charge something
else. A request with a picture of 1280x720 was measured at 2122 input tokens and
29 to 42 output tokens. In version 0.8.0 it was 1869 and 12, so a request now
costs about a fifth more. 1196 of the input tokens are the picture, which counts
as one token for each 28 by 28 pixels, rounded up; the rest is the text.

> cost per hour = requests per hour × (input tokens × 0.10 + output tokens × 0.50) / 1,000,000

If the screen changes all the time, there are at most 720 requests an hour at the
default interval of 5 s, and 240 at 15 s. At list prices and with 42 output
tokens (the two smaller sizes are calculated, not measured):

| Size | Input tokens | For a request | At most for an hour, at `5s` | At `15s` |
| --- | --- | --- | --- | --- |
| `1280x720` | 2122 | $0.00023 | $0.17 | $0.06 |
| `640x360` | 1225 | $0.00014 | $0.10 | $0.03 |
| `320x180` | 1010 | $0.00012 | $0.09 | $0.03 |

At `1280x720`, that is at most $4.03 for 24 hours at `5s`, and $1.34 at `15s`.

`activity-test --remote` shows the real number of tokens, and
`snoopy.camera.activity.remote.tokens` counts them. A longer
`SNOOPY_CAMERA_ACTIVITY_INTERVAL` costs less in proportion. Set a spending limit
for the key where you get it: the camera has none.

It has been tried with only a dozen pictures, all at `1280x720`. How many screens
it gets right at each size has not been measured yet. To do so with your own
labelled screenshots, see `TestEvaluateRemote` in the source.

### The model

The supported model is **TinyCLIP ViT-40M/32** (Text-19M, trained on
LAION-400M), by Microsoft, under the
[MIT licence](https://github.com/microsoft/Cream/blob/main/TinyCLIP/LICENSE).
The licence is installed next to the model, and with the packages in
`/usr/share/licenses/snoopy/tinyclip/`.

`fetch-model` downloads 341 MB, once, and leaves 159 MB in
`/var/lib/snoopy/activity`. Meanwhile it needs about 700 MB there, and 800 MB of
memory. It takes a few seconds on top of the download:

1. It downloads the model and its tokenizer from a fixed revision of
   [onnx-community/TinyCLIP-ViT-40M-32-Text-19M-LAION400M-ONNX](https://huggingface.co/onnx-community/TinyCLIP-ViT-40M-32-Text-19M-LAION400M-ONNX)
   (the [authors' model](https://huggingface.co/wkcn/TinyCLIP-ViT-40M-32-Text-19M-LAION400M)
   in ONNX format), over HTTPS. It accepts only the exact files that this
   version of Snoopy was tested with (SHA-256).
2. It takes the part of the model that looks at pictures.
3. With the other part, which reads text, it works out what the descriptions of
   the activities mean to the model. That part is not kept.
4. It tries the result, and only then puts it in place. If anything fails, what
   was there before stays.

| Flag | |
| --- | --- |
| `--check` | Only check the installed model; exit status 0 if it is usable, 1 if not |
| `--force` | Fetch it again, or replace a model that you imported |
| `--offline DIR` | Take `model.onnx` and `tokenizer.json` from a directory instead of downloading them. The command prints their addresses |
| `--dir DIR` | Install it somewhere else; set `SNOOPY_CAMERA_ACTIVITY_MODEL` to the same. A directory under `/home` cannot be seen by the service |
| `--library FILE` | Another ONNX Runtime library |

It contacts `huggingface.co` and the host under `hf.co` that it sends large
downloads to (currently `us.aws.cdn.hf.co`), and honours `HTTPS_PROXY` and
`NO_PROXY`. The exit status is 0 if all is well, 1 if something failed and 2 if
the command was wrong. **The service itself never downloads a model.**

The directory belongs to root. The service, which runs as a user of its own, can
read but not change it; that is why it is not in `/var/lib/snoopy-camera`, where
the service may write. Removing the packages leaves it: `sudo rm -r
/var/lib/snoopy`.

To see what the model makes of a screenshot, as any user:

```console
$ snoopy-camera activity-test screenshot.png
TinyCLIP ViT-40M/32, threshold 0.7, margin 0.6

screenshot.png: terminal (probability 0.97, margin 0.95, 49.8ms)
  terminal               0.971
  software_development   0.024
  ...
```

`--threshold` and `--margin` show what other limits would do. The answer is an
activity only if its probability is at least the threshold, and ahead of the
next one by at least the margin. Lower limits give fewer `unknown` and more
wrong answers.

### How good it is

With 97 screenshots that were not used to choose the descriptions or the
limits, mostly of applications on Flathub, placed on a desktop:

| The screen shows | Right | `unknown` | Wrong |
| --- | --- | --- | --- |
| One of the activities (82) | 50 | 29 | 3 |
| Something else (15) | 13 | | 2 |

Games and videos are recognised best (14 and 11 of 15). Web pages, editors and
documents are most often `unknown`.

### Using another model

Any model of the CLIP family can be used, if you have it in ONNX format with
32-bit weights (FP32). `import-model` prepares it as `fetch-model` does, from
files that are already there. It connects to nothing, and needs no other tools:

```bash
sudo snoopy-camera import-model --name 'My model' \
  --vision vision_model.onnx --text text_model.onnx \
  --tokenizer tokenizer.json --preprocessor preprocessor_config.json \
  --logit-scale 100
```

**Read the model's licence first.** Some allow only research, or exclude certain
uses. Whether yours is allowed is for you to find out.

| What | Flag | |
| --- | --- | --- |
| Image and text encoder | `--vision`, `--text` | Each in one file, without separate weights. If one file holds both, name it twice |
| Tokenizer | `--tokenizer` | `tokenizer.json`, or a directory with `vocab.json` and `merges.txt`. It has to be CLIP's kind (byte pair encoding). Most models use CLIP's own, if none comes with yours |
| How it wants its pictures | `--preprocessor` | `preprocessor_config.json`; or `--size`, `--interp`, `--crop`, `--mean` and `--std`, which also take precedence |
| Logit scale | `--logit-scale` | Part of what the model learnt: the exponential of `logit_scale` in its weights. With a wrong one the probabilities, and so the limits, are off |
| Padding | `--pad-id` | What follows a short text. 0 suits models trained with OpenCLIP. If the text encoder is sensitive to it, the command says so |
| Limits | `--threshold`, `--margin` | What suits the model. Without them, those for the supported model apply |
| Names | `--vision-input`, `--vision-output`, `--text-input`, `--text-output` | Only if the command cannot tell, or chooses wrongly |

It replaces the model in `/var/lib/snoopy/activity`, or goes to `--dir`. Then
classify a few screenshots of each activity with `activity-test`. If everything
is `unknown`, or the same, one of the settings above is probably wrong. To get
good limits, try them with other screenshots than those you chose them with.

### The library

The packages install Microsoft's [ONNX Runtime](https://onnxruntime.ai) 1.28.0
(MIT licence, `/usr/share/licenses/snoopy/onnxruntime/`) as
`/usr/lib/snoopy/libonnxruntime.so`. It is loaded only if classification is on.
Microsoft's Linux builds from 1.29 on report usage to Microsoft unless told not
to; 1.28.0 has no code for that. The camera also sets
`ORT_DISABLE_TELEMETRY=1`, in case you configure another library.

From the tarball, install `onnxruntime/libonnxruntime.so` there yourself. A
`snoopy-camera` that you build without `-tags onnx` cannot classify by itself,
and says so if it is asked to. A remote model works with it.

### What it costs

With the supported model, measured on one 2.1 GHz Xeon (Sapphire Rapids) core
with a 1920x1080 picture:

| | |
| --- | --- |
| Processor time for each classification | 0.055 s, 5 ms of them to prepare the picture |
| Average at `5s` | 1 to 1.5% of one core while the screen keeps changing, next to nothing while it does not |
| Memory | about 250 MB more |
| Disk | 159 MB |

On a processor with 20 threads, 1% of one
core is 0.05% of the whole. The camera without it takes about 5% of a core,
mostly for the video. The model runs in one thread and never keeps one busy
while it waits. If a classification takes longer than the interval, samples are
skipped, not queued. A still or locked screen costs next to nothing, but the
memory stays in use.

[Saving the frames](#saved-frames) takes about another 0.1 s of processor time
for each one that is classified locally, to make a JPEG of it.

With a [remote model](#use-a-remote-model), preparing a picture takes about 0.1 s
of processor time. The local model is in memory as well, in case it is needed.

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
| 8000/tcp | ONVIF, snoopy-hub and [the archive](#the-archive) (`SNOOPY_CAMERA_ONVIF_PORT`); open it to the hub too |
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
| `-activity=MODE` | `SNOOPY_CAMERA_ACTIVITY` | `off` | [Classify](#activity-classification) what is on the screen: `off`, `local` or `remote`. As a flag it needs the equals sign |
| `-activity-interval` | `SNOOPY_CAMERA_ACTIVITY_INTERVAL` | `5s` | How often; at least `1s` |
| `-activity-model` | `SNOOPY_CAMERA_ACTIVITY_MODEL` | `/var/lib/snoopy/activity` | Directory with [the model](#the-model) |
| `-activity-library` | `SNOOPY_CAMERA_ACTIVITY_LIBRARY` | `/usr/lib/snoopy/libonnxruntime.so` | ONNX Runtime, as installed by the packages |
| `-activity-threshold` | `SNOOPY_CAMERA_ACTIVITY_THRESHOLD` | the model's, `0.7` | Least probability (0-1) of an activity |
| `-activity-margin` | `SNOOPY_CAMERA_ACTIVITY_MARGIN` | the model's, `0.6` | Least distance (0-1) to the second most probable one |
| `-frames` | `SNOOPY_CAMERA_FRAMES` | `true` | While the screen is classified, [save the pictures](#saved-frames) that are |
| `-frames-dir` | `SNOOPY_CAMERA_FRAMES_DIR` | `/var/lib/snoopy-camera/frames` | Where; see `-video-dir` |
| `-frames-days` | `SNOOPY_CAMERA_FRAMES_DAYS` | `30` | Delete them after this many days; `0` never does |
| (none) | `SNOOPY_CAMERA_ARCHIVE_TOKEN` | | Turns on [the archive](#the-archive), and opens it; at least 24 characters, never logged |
| `-archive-max-clip` | `SNOOPY_CAMERA_ARCHIVE_MAX_CLIP` | `1h` | Longest video that the archive gives out at once |
| `-archive-classify-limit` | `SNOOPY_CAMERA_ARCHIVE_CLASSIFY_LIMIT` | `10` | How many saved frames a minute are classified on request; `0` for none |
| `-activity-remote-url` | `SNOOPY_CAMERA_ACTIVITY_REMOTE_URL` | `https://api.anthropic.com` | Where the [remote model](#use-a-remote-model) is; gets pictures of the whole screen |
| `-activity-remote-model` | `SNOOPY_CAMERA_ACTIVITY_REMOTE_MODEL` | `claude-haiku-5-5` | Its name |
| `-activity-remote-size` | `SNOOPY_CAMERA_ACTIVITY_REMOTE_SIZE` | `1280x720` | Largest picture to send |
| `-activity-remote-timeout` | `SNOOPY_CAMERA_ACTIVITY_REMOTE_TIMEOUT` | `10s` | How long to wait for an answer; `1s` to `2m` |
| `-activity-remote-confidence` | `SNOOPY_CAMERA_ACTIVITY_REMOTE_CONFIDENCE` | not asked for | Least confidence (0-1) that the model has to claim |
| (none) | `SNOOPY_CAMERA_ACTIVITY_REMOTE_KEY` or `SNOOPY_CAMERA_ACTIVITY_REMOTE_AUTH_TOKEN` | | What to sign in with there |

## Security

- There is no anonymous access: without a user name and password the service
  does not start. RTSP and stills accept HTTP Digest only, ONVIF requests
  Digest or a WS-UsernameToken digest, so the password itself never crosses
  the network. As with other cameras, the video is not encrypted.
- What ONVIF lets anyone ask before signing in is answered: the clock, the
  host name and the list of services.
- What was saved can be read over the network only if you set a token for
  [the archive](#the-archive). It is another secret than the password, so that
  who may watch the screen now cannot look back.
- The camera cannot be changed over the network, only through `camera.conf`.
- Users cannot read `camera.conf` (mode 0600) or stop the service. They can
  stop their own recorder or send their own pictures instead: the first shows
  as *Snoopy isn't recording*. To enforce recording, see
  [attestation.md](attestation.md).
- The service runs as an unprivileged dynamic user in a systemd sandbox.
- [Activity classification](#activity-classification) is off unless you turn it
  on. What someone does on their computer is personal: tell them, and mind who
  can see the metrics. With `SNOOPY_CAMERA_ACTIVITY=remote`,
  [pictures of the whole screen](#use-a-remote-model) are sent to the configured
  address.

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
| `refused a sign-in ... to the archive` | The token is wrong, or the client signed in with the camera's user name and password |
| `activity classification is off` | The rest of the line says why, and what to run: usually `sudo snoopy-camera fetch-model` |
| `remote activity classification failed` | The line has the reason; `sudo snoopy-camera activity-test --remote PICTURE` shows what the server says |

To check it without a video recorder:

```bash
ffplay -rtsp_transport tcp 'rtsp://USER:PASSWORD@HOST:8555/main'
curl --digest -u USER -o screen.jpg http://HOST:8000/onvif/snapshot.jpg
```
