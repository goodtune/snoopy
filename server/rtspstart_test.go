package main

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeRecord struct {
	mu      sync.Mutex
	history [][]mdnsService
	err     error
	closed  int
}

func (f *fakeRecord) Update(s []mdnsService) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history = append(f.history, s)
	return f.err
}
func (f *fakeRecord) GetServiceName() string { return "desk [7]" }
func (f *fakeRecord) Close() error           { f.mu.Lock(); defer f.mu.Unlock(); f.closed++; return nil }

// published lists each advertisement as "type:port[+rtsp]" items.
func (f *fakeRecord) published() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, services := range f.history {
		var items []string
		for _, s := range services {
			item := fmt.Sprintf("%s:%d", s.typ, s.port)
			if strings.Contains(strings.Join(txtStrings(s.txt), " "), "rtsp=8554") {
				item += "+rtsp"
			}
			items = append(items, item)
		}
		out = append(out, strings.Join(items, " "))
	}
	return out
}

func testAdvertiser(rec *fakeRecord, httpAddr string) *advertiser {
	return &advertiser{
		services: func(up bool) []mdnsService { return advertisedServices("1", httpAddr, 8900, up, "0.0.0.0", 8554) },
		publish:  func(s []mdnsService) (mdnsRecord, error) { return rec, rec.Update(s) },
		named:    func(string) {},
	}
}

// fakeFFmpegInPath puts something called ffmpeg first in PATH.
func fakeFFmpegInPath(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // test
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func logRecorder() (func(string, ...any), func() []string) {
	var mu sync.Mutex
	var lines []string
	return func(f string, a ...any) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf(f, a...))
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), lines...)
		}
}

func startStarter(ctx context.Context, start func(context.Context) (*rtspStreamer, error), started func(), backoff time.Duration, logf func(string, ...any)) *rtspStarter {
	return newRTSPStarter(ctx, start, started, backoff, 4*backoff, logf)
}

// TestRTSPStartsAfterFailedProbes: a probe that fails twice delays the
// stream and its advertisement but does not disable it.
func TestRTSPStartsAfterFailedProbes(t *testing.T) {
	fakeFFmpegInPath(t)
	rec := &fakeRecord{}
	ad := testAdvertiser(rec, "0.0.0.0")
	cfg := rtspConfig{enabled: true, addr: "127.0.0.1", port: freePort(t), codec: rtspCodecAuto}
	placeholder := solidJPEG(t, 64, 48, color.RGBA{A: 255})
	probes := 0
	allow := make(chan struct{})
	start := func(ctx context.Context) (*rtspStreamer, error) {
		return startRTSP(ctx, cfg, newFrameHub(), placeholder, func(context.Context, string) (string, error) {
			if probes++; probes <= 2 {
				return "", errors.New("signal: killed")
			}
			<-allow
			return encodersOutput("mpeg4"), nil
		})
	}
	logf, lines := logRecorder()
	s := startStarter(context.Background(), start, ad.RTSPStarted, 10*time.Millisecond, logf)
	s.waitFirst(context.Background(), 5*time.Second)
	ad.Start()
	if got := rec.published(); len(got) != 1 || got[0] != "_snoopy._tcp:8900" {
		t.Fatalf("advertised %q before RTSP started", got)
	}
	close(allow)
	waitUntil(t, "the advertisement update", func() bool { return len(rec.published()) == 2 })
	if got := rec.published()[1]; got != "_snoopy._tcp:8900+rtsp _rtsp._tcp:8554" {
		t.Fatalf("advertised %q after RTSP started", got)
	}
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.port))
	if err != nil {
		t.Fatalf("RTSP is not listening: %v", err)
	}
	_ = conn.Close()
	if got := lines(); len(got) != 2 || !strings.Contains(got[0], "retrying") || !strings.Contains(got[1], "attempt 3") {
		t.Errorf("log = %q, want one line for the spell and one for the start", got)
	}
	s.Close()
	ad.Close()
	if rec.closed != 1 {
		t.Errorf("record closed %d times", rec.closed)
	}
	if conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.port)); err == nil {
		_ = conn.Close()
		t.Error("RTSP still listening after Close")
	}
}

func TestRTSPStarterCancelDuringBackoff(t *testing.T) {
	logf, _ := logRecorder()
	s := startStarter(context.Background(), func(context.Context) (*rtspStreamer, error) { return nil, errors.New("busy") },
		func() { t.Error("started") }, time.Hour, logf)
	s.waitFirst(context.Background(), 5*time.Second)
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return")
	}
}

func TestRTSPPermanentFailuresAreNotRetried(t *testing.T) {
	run := func(t *testing.T, probe func(context.Context, string) (string, error)) {
		t.Helper()
		logf, lines := logRecorder()
		attempts := 0
		s := startStarter(context.Background(), func(ctx context.Context) (*rtspStreamer, error) {
			attempts++
			return startRTSP(ctx, rtspConfig{codec: rtspCodecH264}, newFrameHub(), nil, probe)
		}, func() { t.Error("started") }, time.Millisecond, logf)
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
			t.Fatal("still trying")
		}
		s.Close()
		if got := lines(); attempts != 1 || len(got) != 1 || !strings.Contains(got[0], "disabled") {
			t.Errorf("%d attempts, log %q", attempts, got)
		}
	}
	t.Run("no encoder", func(t *testing.T) {
		fakeFFmpegInPath(t)
		run(t, func(context.Context, string) (string, error) { return encodersOutput("mpeg4"), nil })
	})
	t.Run("no ffmpeg", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		run(t, listEncoders)
	})
}

func TestAdvertiser(t *testing.T) {
	t.Run("RTSP first", func(t *testing.T) {
		rec := &fakeRecord{}
		ad := testAdvertiser(rec, "0.0.0.0")
		ad.RTSPStarted()
		ad.Start()
		if got := rec.published(); len(got) != 1 || !strings.Contains(got[0], "_rtsp._tcp") {
			t.Errorf("advertised %q, want everything at once", got)
		}
	})
	t.Run("only RTSP reachable", func(t *testing.T) {
		rec := &fakeRecord{}
		ad := testAdvertiser(rec, "127.0.0.1")
		ad.Start()
		if got := rec.published(); len(got) != 0 {
			t.Errorf("advertised %q for loopback", got)
		}
		ad.RTSPStarted()
		if got := rec.published(); len(got) != 1 || got[0] != "_rtsp._tcp:8554" {
			t.Errorf("advertised %q", got)
		}
	})
	t.Run("after Close", func(t *testing.T) {
		rec := &fakeRecord{}
		ad := testAdvertiser(rec, "0.0.0.0")
		ad.Start()
		ad.Close()
		ad.RTSPStarted()
		if got := rec.published(); len(got) != 1 {
			t.Errorf("advertised %q after Close", got)
		}
	})
}
