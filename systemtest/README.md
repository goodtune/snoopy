# System tests

Tests of a running `snoopy-camera`, using an independent ONVIF client
([onvif-go](https://github.com/0x524a/onvif-go)) as a video recorder would:
signing in, the camera's description, its stream address and still picture,
refused sign-ins, and motion events. They are a Go module of their own, so
that the client does not become a dependency of the server.

## Without a desktop

```bash
./run-local.sh
```

builds `snoopy-camera` from this checkout, starts it on loopback with test
credentials and runs the tests, except the motion test. It needs Go and
ffmpeg. CI does the same. It uses ports 18000 and 18001; set
`SNOOPY_TEST_PORT` to use another port and the one after it.

## Against a desktop

From a computer that can reach the camera's ONVIF port:

```bash
cd systemtest
read -rs SNOOPY_CAMERA_PASSWORD && export SNOOPY_CAMERA_PASSWORD
SNOOPY_TEST_CAMERA=http://HOST:8000 SNOOPY_CAMERA_USER=USER \
  go test -tags system -count=1 -v ./...
```

| Variable | Meaning |
| --- | --- |
| `SNOOPY_TEST_CAMERA` | The camera's address, `http://HOST:8000` |
| `SNOOPY_CAMERA_USER`, `SNOOPY_CAMERA_PASSWORD` | Its sign-in, as in `/etc/snoopy/camera.conf` |
| `SNOOPY_TEST_MOTION` | Set to `1` to run the motion test too |

A test whose variables are not set is skipped. The two computers' clocks must
agree to within five minutes, or the sign-in is refused.

The motion test needs someone logged in, the screen unlocked, and something
moving on it, such as a video. It waits up to a minute. If motion is already
on, the camera says so in its first message (`Initialized` rather than
`Changed`), and that passes the test too.
