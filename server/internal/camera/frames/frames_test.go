package frames

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"snoopy/internal/telemetry"
)

func TestReadRefusesWhatWriteDoesNotSend(t *testing.T) {
	var b bytes.Buffer
	if err := Write(&b, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := Write(&b, []byte("two")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"one", "two"} {
		if got, err := Read(&b); err != nil || string(got) != want {
			t.Errorf("Read = %q, %v", got, err)
		}
	}
	if err := Write(&b, nil); err == nil {
		t.Error("empty picture sent")
	}
	for _, in := range []string{"", "SNPF", "JPEG\x00\x00\x00\x01x", "SNPF\xff\xff\xff\xff", "SNPF\x00\x00\x00\x00", "SNPF\x00\x00\x00\x05abc"} {
		if _, err := Read(bytes.NewReader([]byte(in))); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

// The recorder may start before the camera service and outlive it. However
// long the service is away, that is one line in the log.
func TestSenderReconnects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	var seq uint64
	var mu sync.Mutex
	var lines []string
	logf := func(f string, a ...any) { mu.Lock(); defer mu.Unlock(); lines = append(lines, fmt.Sprintf(f, a...)) }
	go func() {
		defer close(done)
		Sender{
			Socket: path, Every: time.Millisecond, Retry: 10 * time.Millisecond, Log: telemetry.Logf(logf),
			Latest: func() ([]byte, uint64) { seq++; return []byte("picture"), seq },
		}.Run(ctx)
	}()
	for range 2 {
		time.Sleep(100 * time.Millisecond) // several attempts
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		if got, err := Read(c); err != nil || string(got) != "picture" {
			t.Errorf("Read = %q, %v", got, err)
		}
		_ = l.Close()
		_ = c.Close()
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	want := []string{"No connection", "Sending", "No connection", "Sending", "No connection"}
	if len(lines) != len(want) {
		t.Fatalf("log = %q, want %d lines", lines, len(want))
	}
	for i, w := range want {
		if !strings.HasPrefix(lines[i], w) {
			t.Errorf("line %d = %q, want %q", i, lines[i], w)
		}
	}
}
