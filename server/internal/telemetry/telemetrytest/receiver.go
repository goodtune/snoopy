package telemetrytest

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
)

// LogReceiver is a collector for a whole component: it takes logs over
// OTLP/HTTP.
type LogReceiver struct {
	*httptest.Server
	mu    sync.Mutex
	lines []string
}

// NewLogReceiver starts a receiver. The environment then sends the logs of a
// component there, and no other signal.
func NewLogReceiver(t testing.TB) *LogReceiver {
	t.Helper()
	r := &LogReceiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body := io.Reader(req.Body)
		if req.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(req.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			body = z
		}
		var m collogs.ExportLogsServiceRequest
		b, err := io.ReadAll(body)
		if err == nil {
			err = proto.Unmarshal(b, &m)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, rl := range m.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, rec := range sl.LogRecords {
					r.lines = append(r.lines, rec.Body.GetStringValue())
				}
			}
		}
	}))
	t.Cleanup(r.Close)
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "OTEL_") {
			t.Setenv(k, "")
		}
	}
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", r.URL+"/v1/logs")
	return r
}

// Lines returns the messages that have arrived.
func (r *LogReceiver) Lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines)
}

// WantFatal checks the logs of a component that could not start: the collector
// has its first line and the reason, and stderr only says where logs go, and
// the reason.
func (r *LogReceiver) WantFatal(t testing.TB, stderr, first, reason string) {
	t.Helper()
	got := strings.Split(strings.TrimSpace(stderr), "\n")
	if len(got) != 2 || !strings.Contains(got[0], "logs are exported over OTLP to "+r.Listener.Addr().String()) || !strings.Contains(got[1], reason) {
		t.Errorf("stderr = %q", got)
	}
	sent := r.Lines()
	has := func(s string) bool {
		return slices.ContainsFunc(sent, func(l string) bool { return strings.Contains(l, s) })
	}
	if !has(first) || !has(reason) {
		t.Errorf("the collector has %q", sent)
	}
}
