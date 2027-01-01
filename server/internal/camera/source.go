package camera

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"snoopy/internal/camera/frames"
)

// maxSenders bounds simultaneous recorder connections (one per logged-in
// user is normal), and maxPerUser what one user can take of them.
const (
	maxSenders = 32
	maxPerUser = 4
)

// picture is the newest JPEG a user's recorder sent.
type picture struct {
	jpeg []byte
	at   time.Time
	seq  uint64
}

// source receives pictures from recorders and keeps the newest one per
// user. Which user may be shown is decided by the session on the screen,
// not here.
type source struct {
	in  *instruments
	now func() time.Time
	// peerUID identifies the sender (SO_PEERCRED; replaceable in tests).
	peerUID func(*net.UnixConn) (uint32, error)

	mu      sync.Mutex
	latest  map[uint32]picture
	senders map[uint32]int
	conns   map[*net.UnixConn]uint32
	total   int
	seq     uint64
}

func newSource(in *instruments) *source {
	s := &source{
		in: in, now: time.Now, peerUID: peerUID,
		latest: map[uint32]picture{}, senders: map[uint32]int{}, conns: map[*net.UnixConn]uint32{},
	}
	in.sources = s.count
	return s
}

// count returns how many recorders are connected.
func (s *source) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// listenFrames opens the socket every local user may connect to.
func listenFrames(path string) (*net.UnixListener, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSocket != 0 {
		_ = os.Remove(path) // left behind by a crash
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o666); err != nil { //nolint:gosec // any user's recorder may connect; the peer is checked
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}

// serve accepts recorders until ctx is done.
func (s *source) serve(ctx context.Context, l *net.UnixListener) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("frame socket: %w", err)
		}
		uid, err := s.peerUID(c)
		if err != nil || !s.enter(uid) {
			_ = c.Close()
			continue
		}
		go s.receive(ctx, c, uid)
	}
}

func (s *source) enter(uid uint32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= maxSenders || s.senders[uid] >= maxPerUser {
		return false
	}
	s.total++
	s.senders[uid]++
	return true
}

func (s *source) leave(uid uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total--
	if s.senders[uid]--; s.senders[uid] == 0 {
		delete(s.senders, uid)
		delete(s.latest, uid)
	}
}

func (s *source) receive(ctx context.Context, c *net.UnixConn, uid uint32) {
	defer s.leave(uid)
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	s.mu.Lock()
	s.conns[c] = uid
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
	s.in.log.Info(fmt.Sprintf("recorder of uid %d connected", uid), "uid", uid)
	for {
		b, err := frames.Read(c)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				s.in.log.Info(fmt.Sprintf("recorder of uid %d disconnected: %v", uid, err), "uid", uid)
			}
			return
		}
		s.mu.Lock()
		s.seq++
		s.latest[uid] = picture{jpeg: b, at: s.now(), seq: s.seq}
		s.mu.Unlock()
		s.in.framesReceived.Add(ctx, 1)
	}
}

// saved tells uid's recorder that the video up to now is safely stored.
func (s *source) saved(uid uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c, u := range s.conns {
		if u == uid {
			// A recorder that does not read these misses out, no more.
			_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
			_, _ = c.Write([]byte{frames.Saved})
		}
	}
}

// newest returns the last picture uid's recorder sent.
func (s *source) newest(uid uint32) (picture, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.latest[uid]
	return p, ok
}
