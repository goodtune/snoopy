package camera

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/auth"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"

	"snoopy/internal/telemetry"
)

// rtspServer serves the camera's one stream, at any path, to readers who
// know the user name and password. RTP goes over the RTSP connection (TCP)
// only. Nobody can publish to it.
type rtspServer struct {
	user, password string
	in             *instruments
	server         *gortsplib.Server

	mu       sync.Mutex
	stream   *gortsplib.ServerStream
	media    *description.Media
	enc      *rtph264.Encoder
	sps, pps []byte
	t0       time.Time
	tsOffset uint32

	readersMu sync.Mutex // not mu: gortsplib calls back while it is held
	readers   map[*gortsplib.ServerSession]struct{}
}

// count returns how many readers are watching.
func (s *rtspServer) count() int {
	s.readersMu.Lock()
	defer s.readersMu.Unlock()
	return len(s.readers)
}

// OnSessionClose forgets a reader.
func (s *rtspServer) OnSessionClose(ctx *gortsplib.ServerHandlerOnSessionCloseCtx) {
	s.readersMu.Lock()
	defer s.readersMu.Unlock()
	delete(s.readers, ctx.Session)
}

func startRTSP(addr string, port int, user, password string, in *instruments) (*rtspServer, error) {
	s := &rtspServer{user: user, password: password, in: in, readers: map[*gortsplib.ServerSession]struct{}{}}
	in.readers = s.count
	s.server = &gortsplib.Server{
		Handler:        s,
		RTSPAddress:    net.JoinHostPort(addr, strconv.Itoa(port)),
		WriteQueueSize: 1024,
		// Digest only: the password never crosses the network in clear.
		AuthMethods: []auth.VerifyMethod{auth.VerifyMethodDigestMD5},
	}
	if err := s.server.Start(); err != nil {
		return nil, fmt.Errorf("RTSP server on %s: %w", s.server.RTSPAddress, err)
	}
	return s, nil
}

func (s *rtspServer) close() {
	s.server.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream != nil {
		s.stream.Close()
		s.stream = nil
	}
}

// publish sends one encoded frame to every reader. The stream starts with
// the first keyframe and is replaced only if the encoder's parameters change.
func (s *rtspServer) publish(au accessUnit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sps, pps := au.params(); au.key && sps != nil && pps != nil && (!bytes.Equal(sps, s.sps) || !bytes.Equal(pps, s.pps)) {
		if err := s.open(sps, pps); err != nil {
			s.in.log.Error(fmt.Sprintf("RTSP: cannot create stream: %v", err))
			return
		}
	}
	if s.stream == nil {
		return // wait for a keyframe with parameters
	}
	nals := au.nals
	if sps, _ := au.params(); au.key && sps == nil {
		nals = append([][]byte{s.sps, s.pps}, nals...)
	}
	pkts, err := s.enc.Encode(nals)
	if err != nil {
		s.in.log.Warn(fmt.Sprintf("RTSP: packetise: %v", err))
		return
	}
	now := time.Now()
	ts := s.tsOffset + uint32(now.Sub(s.t0)*90000/time.Second) //nolint:gosec // RTP time wraps
	for _, p := range pkts {
		p.Timestamp = ts
		if err := s.stream.WritePacketRTPWithNTP(s.media, p, now); err != nil {
			s.in.log.Warn(fmt.Sprintf("RTSP: write: %v", err))
			return
		}
	}
}

func (s *rtspServer) open(sps, pps []byte) error {
	if s.stream != nil {
		s.in.log.Warn("RTSP: stream parameters changed; readers must reconnect")
		s.stream.Close()
		s.stream = nil
	}
	f := &format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: sps, PPS: pps}
	enc, err := f.CreateEncoder()
	if err != nil {
		return err
	}
	media := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{f}}
	st := &gortsplib.ServerStream{Server: s.server, Desc: &description.Session{Title: "snoopy-camera", Medias: []*description.Media{media}}}
	if err := st.Initialize(); err != nil {
		return err
	}
	var r [4]byte
	_, _ = rand.Read(r[:])
	s.stream, s.media, s.enc, s.sps, s.pps = st, media, enc, sps, pps
	s.t0, s.tsOffset = time.Now(), binary.BigEndian.Uint32(r[:])
	return nil
}

// profile names the stream's H.264 profile as ONVIF does.
func (s *rtspServer) profile() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sps) > 1 {
		switch s.sps[1] {
		case 66:
			return "Baseline"
		case 77:
			return "Main"
		}
	}
	return "High"
}

func (s *rtspServer) current() *gortsplib.ServerStream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stream
}

// OnRequest maps every URL to one path, so that whatever path a viewer uses
// reaches the stream. The original URL is kept for the digest check, which
// covers it.
func (s *rtspServer) OnRequest(_ *gortsplib.ServerConn, req *base.Request) {
	if req.URL == nil {
		return
	}
	if req.Header == nil {
		req.Header = base.Header{}
	}
	req.Header[origURLHeader] = base.HeaderValue{req.URL.String()}
	u := req.URL.Clone()
	track := ""
	for _, part := range []string{u.RawQuery, u.Path} {
		if i := strings.LastIndex(part, "/trackID="); i >= 0 {
			track = part[i:]
			break
		}
	}
	u.Path, u.RawPath, u.RawQuery = "/screen"+track, "", ""
	req.URL = u
}

const origURLHeader = "X-Snoopy-Original-Url"

func (s *rtspServer) authorized(conn *gortsplib.ServerConn, req *base.Request) bool {
	r := *req
	if o := req.Header[origURLHeader]; len(o) == 1 {
		if u, err := base.ParseURL(o[0]); err == nil {
			r.URL = u
		}
	}
	return conn.VerifyCredentials(&r, s.user, s.password)
}

func (s *rtspServer) serve(conn *gortsplib.ServerConn, req *base.Request) (*base.Response, *gortsplib.ServerStream, error) {
	if !s.authorized(conn, req) {
		if len(req.Header["Authorization"]) > 0 { // without, it only asks for the challenge
			s.in.authFailed("rtsp")
		}
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	st := s.current()
	if st == nil {
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, st, nil
}

// OnDescribe describes the stream to a reader.
func (s *rtspServer) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return s.serve(ctx.Conn, ctx.Request)
}

// OnSetup prepares a reader.
func (s *rtspServer) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if ctx.Session.State() == gortsplib.ServerSessionStatePreRecord {
		return &base.Response{StatusCode: base.StatusForbidden}, nil, errors.New("publishing is not allowed")
	}
	return s.serve(ctx.Conn, ctx.Request)
}

// OnAnnounce refuses publishers.
func (s *rtspServer) OnAnnounce(ctx *gortsplib.ServerHandlerOnAnnounceCtx) (*base.Response, error) {
	s.in.log.Warn("RTSP: refused a publish attempt",
		telemetry.LocalText("RTSP: refused publish attempt from %s", ctx.Conn.NetConn().RemoteAddr()))
	return &base.Response{StatusCode: base.StatusForbidden}, errors.New("publishing is not allowed")
}

// OnPlay logs who started watching.
func (s *rtspServer) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	s.in.log.Info("RTSP: a viewer started watching",
		telemetry.LocalText("RTSP: %s started watching", ctx.Conn.NetConn().RemoteAddr()))
	s.readersMu.Lock()
	s.readers[ctx.Session] = struct{}{}
	s.readersMu.Unlock()
	return &base.Response{StatusCode: base.StatusOK}, nil
}
