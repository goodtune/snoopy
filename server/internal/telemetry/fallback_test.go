package telemetry

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
)

// bodies returns the text of every log record that has arrived.
func (c *collector) bodies() (out []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.logs {
		out = append(out, logBodies(r)...)
	}
	return out
}

func logBodies(r *collogs.ExportLogsServiceRequest) (out []string) {
	for _, rl := range r.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, rec := range sl.LogRecords {
				out = append(out, rec.Body.GetStringValue())
			}
		}
	}
	return out
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// Logs go to the collector only, to the local log while it is away, and to the
// collector only again.
func TestLogFallback(t *testing.T) {
	// Each returns the collector's address and how to break and repair it.
	for name, start := range map[string]func(*testing.T, *collector) (url string, down, up func()){
		"refusing": func(t *testing.T, c *collector) (string, func(), func()) {
			addr := c.Listener.Addr().String()
			return c.URL, c.Close, func() {
				l, err := net.Listen("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				s := &httptest.Server{Listener: l, Config: &http.Server{Handler: c.Config.Handler}} //nolint:gosec // a test
				s.Start()
				t.Cleanup(s.Close)
			}
		},
		"hanging": func(t *testing.T, c *collector) (string, func(), func()) {
			var hang atomic.Bool
			over := make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for hang.Load() {
					select {
					case <-over:
						return
					case <-time.After(5 * time.Millisecond):
					}
				}
				c.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(func() { close(over); s.Close() })
			return s.URL, func() { hang.Store(true) }, func() { hang.Store(false) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)
			c := newCollector(t)
			url, down, up := start(t, c)
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", url+"/v1/logs")
			t.Setenv("OTEL_BLRP_SCHEDULE_DELAY", "10")
			var l lines
			tel, stop := setup(t.Context(), options(&l), os.Getenv, ShutdownTimeout, 100*time.Millisecond)

			tel.Log.Info("one")
			eventually(t, "the first line arrives", func() bool { return slices.Contains(c.bodies(), "one") })

			down()
			began := time.Now()
			tel.Log.Info("two", LocalText("two in /full"))
			if d := time.Since(began); d > time.Second {
				t.Errorf("logging took %s", d)
			}
			eventually(t, "the held line is written", func() bool { return l.containing("two in /full") == 1 })
			tel.Log.Info("three") // at once from now on
			if l.containing("three") != 1 {
				t.Error("a line is not in the local log while the collector is away")
			}

			up()
			eventually(t, "recovery", func() bool {
				if l.containing("delivered to the collector again") > 0 {
					return true
				}
				tel.Log.Info("knock") // an export shows that the collector is back
				time.Sleep(20 * time.Millisecond)
				return false
			})
			tel.Log.Info("four")
			stop()

			l.mu.Lock()
			defer l.mu.Unlock()
			got := slices.DeleteFunc(slices.Clone(l.all), func(s string) bool { return s == "knock" })
			if len(got) != 5 || !strings.HasPrefix(got[0], "Telemetry enabled") || !strings.Contains(got[1], "cannot be delivered (logs)") ||
				got[2] != "two in /full" || got[3] != "three" || !strings.HasPrefix(got[4], "Logs are delivered to the collector again") {
				t.Errorf("local log = %q", got)
			}
			b := c.bodies()
			if !slices.Contains(b, "four") || slices.IndexFunc(b, func(s string) bool { return strings.HasPrefix(s, "Logs are delivered") }) < 0 {
				t.Errorf("the collector has %q", b)
			}
		})
	}
}

// A burst that the queue has no room for is not lost.
func TestLogQueueOverflow(t *testing.T) {
	var l lines
	r := &reporter{local: l.add, queue: 2}
	now := time.Now()
	for i, s := range []string{"a", "b", "c", "d"} {
		if r.line(s, now.Add(time.Duration(i)), false); i == 1 && len(l.all) != 0 {
			t.Errorf("local log = %q", l.all)
		}
	}
	if len(l.all) != 5 || !strings.Contains(l.all[0], "the queue is full") || !slices.Equal(l.all[1:], []string{"a", "b", "c", "d"}) {
		t.Errorf("local log = %q", l.all)
	}
}

// What was not delivered when the component ends is in the local log.
func TestUndeliveredAtExit(t *testing.T) {
	clearEnv(t)
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer func() { close(release); s.Close() }()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", s.URL)
	var l lines
	tel, stop := setup(t.Context(), options(&l), os.Getenv, 100*time.Millisecond, stalled)
	tel.Log.Info("last words")
	stop()
	tel.Log.Info("after the end")
	if l.equal("last words") != 1 || l.equal("after the end") != 1 || l.containing("cannot be delivered") != 1 {
		t.Errorf("local log = %q", l.all)
	}
}

func TestAlsoLocal(t *testing.T) {
	clearEnv(t)
	c := newCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", c.URL+"/v1/logs")
	var l lines
	tel, stop := Setup(t.Context(), options(&l))
	tel.Log.Error("ERROR: the end", AlsoLocal)
	stop()
	if l.equal("ERROR: the end") != 1 || len(l.all) != 2 || !slices.Equal(c.bodies(), []string{"the end"}) {
		t.Errorf("local log = %q, collector = %q", l.all, c.bodies())
	}
	if a := attrs(c.logs[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0].Attributes); len(a) != 1 {
		t.Errorf("attributes = %v", a)
	}
}

// Failing logs explain everything; other signals have their own line only
// while logs work.
func TestOneNoticePerOutage(t *testing.T) {
	var l lines
	r := &reporter{local: l.add, remote: l.add, queue: 9}
	refused := errors.New("refused")
	r.exported(metrics, refused)
	r.logsFailed(refused)
	r.exported(traces, refused)
	r.logsDelivered(nil)
	r.exported(traces, nil)
	r.exported(metrics, nil)
	if l.containing("(metrics)") != 1 || l.containing("(logs)") != 1 || l.containing("delivered to the collector again") != 2 || len(l.all) != 4 {
		t.Errorf("local log = %q", l.all)
	}
}

// The shutdown cuts off the last export of metrics; that is no news.
func TestNoNoticeWhileEnding(t *testing.T) {
	var l lines
	r := &reporter{local: l.add, queue: 9}
	if r.end() {
		t.Error("the collector is away")
	}
	r.exported(metrics, errors.New("cut off"))
	r.close()
	if len(l.all) != 0 {
		t.Errorf("local log = %q", l.all)
	}
}

func TestLogsAddress(t *testing.T) {
	for endpoint, want := range map[string]string{
		"http://127.0.0.1:4318":                              "127.0.0.1:4318",
		"https://someone:hunter2@logs.example.net/x?token=1": "logs.example.net:443",
		"http://[2001:db8::1]":                               "[2001:db8::1]:80",
	} {
		if got := logsAddress(func(k string) string {
			return map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": endpoint}[k]
		}); got != want {
			t.Errorf("%s: %q, want %q", endpoint, got, want)
		}
	}
}
