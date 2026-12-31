package frames

import (
	"bytes"
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"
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

// The recorder may start before the camera service and outlive it.
func TestSenderReconnects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	var seq uint64
	go func() {
		defer close(done)
		Sender{
			Socket: path, Every: time.Millisecond, Retry: 10 * time.Millisecond, Logf: func(string, ...any) {},
			Latest: func() ([]byte, uint64) { seq++; return []byte("picture"), seq },
		}.Run(ctx)
	}()
	for range 2 {
		time.Sleep(20 * time.Millisecond)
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
		_ = c.Close()
		_ = l.Close()
	}
	cancel()
	<-done
}
