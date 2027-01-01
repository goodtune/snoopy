// Package frames carries captured screen pictures from the recorder (a user
// service) to snoopy-camera (a system service) over a local Unix socket.
//
// Each message to the camera is the 4 bytes "SNPF", a big-endian
// uint32 length and that many bytes of JPEG. The receiver learns who is
// sending from the socket's peer credentials, never from the messages. The
// camera answers with a Saved byte every few seconds while it is storing the
// video of that user's screen.
package frames

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"
)

// DefaultSocket is where snoopy-camera listens.
const DefaultSocket = "/run/snoopy-camera/frames.sock"

// MaxBytes bounds one picture.
const MaxBytes = 32 << 20

const magic = "SNPF"

// Saved is what the camera sends when the video up to now is on its disk.
const Saved = 'S'

// Write sends one picture.
func Write(w io.Writer, jpeg []byte) error {
	if len(jpeg) == 0 || len(jpeg) > MaxBytes {
		return fmt.Errorf("picture of %d bytes", len(jpeg))
	}
	msg := make([]byte, 8, 8+len(jpeg))
	copy(msg, magic)
	binary.BigEndian.PutUint32(msg[4:], uint32(len(jpeg))) //nolint:gosec // at most MaxBytes
	_, err := w.Write(append(msg, jpeg...))
	return err
}

// Read returns the next picture.
func Read(r io.Reader) ([]byte, error) {
	var h [8]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	if string(h[:4]) != magic {
		return nil, errors.New("not a picture message")
	}
	n := binary.BigEndian.Uint32(h[4:])
	if n == 0 || n > MaxBytes {
		return nil, fmt.Errorf("picture of %d bytes", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}

// Sender sends the recorder's newest picture to snoopy-camera whenever it
// is running. It never affects recording: without the service it only tries
// to connect every Retry, and says so once until the service is back.
type Sender struct {
	Socket string
	// Latest returns the newest picture and a number that changes with it.
	Latest func() ([]byte, uint64)
	Every  time.Duration // how often Latest is checked
	Retry  time.Duration // wait before connecting again
	Log    *slog.Logger
	// OnConnected, if set, is told when the service is there and when it is
	// not any more.
	OnConnected func(bool)
	// OnSaved, if set, is called for every Saved.
	OnSaved func()
}

// Run sends until ctx is done.
func (s Sender) Run(ctx context.Context) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	reported := false // that the service is away
	for {
		conn, err := dialer.DialContext(ctx, "unix", s.Socket)
		if err == nil {
			reported = false
			s.Log.Info("Sending pictures to snoopy-camera")
			s.connected(true)
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			go s.answers(conn)
			err = s.send(ctx, conn)
			stop()
			_ = conn.Close()
			s.connected(false)
		}
		if ctx.Err() == nil && !reported {
			reported = true
			s.Log.Warn(fmt.Sprintf("No connection to snoopy-camera, so nobody sees the live picture; recording goes on, and pictures are sent once the service is there: %v", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.Retry):
		}
	}
}

func (s Sender) connected(yes bool) {
	if s.OnConnected != nil {
		s.OnConnected(yes)
	}
}

// answers reads what the camera says until the connection is closed.
func (s Sender) answers(conn net.Conn) {
	buf := make([]byte, 64)
	for {
		n, err := conn.Read(buf)
		if n > 0 && s.OnSaved != nil && buf[n-1] == Saved {
			s.OnSaved()
		}
		if err != nil {
			return
		}
	}
}

func (s Sender) send(ctx context.Context, conn net.Conn) error {
	t := time.NewTicker(s.Every)
	defer t.Stop()
	var last uint64
	for {
		if b, seq := s.Latest(); b != nil && seq != last {
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := Write(conn, b); err != nil {
				return err
			}
			last = seq
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}
