package main

import (
	"bufio"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeShell exports org.gnome.Shell.Screencast on a bus. It tells callers'
// names to calls and answers each call when told to.
type fakeShell struct {
	calls  chan string
	answer chan string
}

func (s *fakeShell) Screencast(sender dbus.Sender, _ string, _ map[string]dbus.Variant) (bool, string, *dbus.Error) {
	s.calls <- string(sender)
	return true, <-s.answer, nil
}

// TestDBusScreencasterPendingStart checks the client against a real bus: a
// start waits for its answer, and Reconnect ends it by making its sender
// disappear, which is what GNOME Shell cancels a start on.
func TestDBusScreencasterPendingStart(t *testing.T) {
	daemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed")
	}
	cmd := exec.Command(daemon, "--session", "--nofork", "--print-address")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", strings.TrimSpace(addr))

	server, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	shell := &fakeShell{calls: make(chan string, 4), answer: make(chan string, 4)}
	if err := server.Export(shell, objPath, iface); err != nil {
		t.Fatal(err)
	}
	if _, err := server.RequestName(dest, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}

	sc, err := newDBusScreencaster()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sc.Close() })
	start := func() chan startAnswer {
		ch := make(chan startAnswer, 1)
		go func() { file, err := sc.Start("x"); ch <- startAnswer{file, err} }()
		return ch
	}
	receive := func(ch chan startAnswer) startAnswer {
		t.Helper()
		select {
		case a := <-ch:
			return a
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return")
			return startAnswer{}
		}
	}

	first := start()
	old := <-shell.calls
	if err := sc.Ping(); err != nil {
		t.Errorf("Ping while a start is pending: %v", err)
	}
	if err := sc.Reconnect(); err != nil {
		t.Fatal(err)
	}
	if a := receive(first); a.err == nil {
		t.Errorf("dropped start returned %q", a.file)
	}
	waitFor(t, 5*time.Second, "the old sender to disappear", func() bool {
		var owned bool
		err := server.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, old).Store(&owned)
		return err == nil && !owned
	})
	shell.answer <- "nobody.mp4"

	second := start()
	if sender := <-shell.calls; sender == old {
		t.Error("the new request came from the old connection")
	}
	shell.answer <- "b.mp4"
	if a := receive(second); a.err != nil || a.file != "b.mp4" {
		t.Errorf("start = %q, %v", a.file, a.err)
	}
}
