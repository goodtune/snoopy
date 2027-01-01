package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

// clearEnv removes telemetry settings of whoever runs the tests, and proxies.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "OTEL_") {
			t.Setenv(k, "")
		}
	}
}

type lines struct {
	mu  sync.Mutex
	all []string
}

func (l *lines) add(s string) { l.mu.Lock(); defer l.mu.Unlock(); l.all = append(l.all, s) }

func (l *lines) count(match func(string) bool) (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, x := range l.all {
		if match(x) {
			n++
		}
	}
	return n
}

func (l *lines) containing(s string) int {
	return l.count(func(x string) bool { return strings.Contains(x, s) })
}

func (l *lines) equal(s string) int { return l.count(func(x string) bool { return x == s }) }

// collector is an OTLP/HTTP receiver.
type collector struct {
	*httptest.Server
	mu      sync.Mutex
	metrics []*colmetrics.ExportMetricsServiceRequest
	logs    []*collogs.ExportLogsServiceRequest
	traces  []*coltrace.ExportTraceServiceRequest
	headers []http.Header
}

func newCollector(t *testing.T) *collector {
	c := &collector{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			body, _ = gzip.NewReader(r.Body)
		}
		b, err := io.ReadAll(body)
		if err != nil || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Errorf("%s: %v, %v", r.URL.Path, err, r.Header)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.headers = append(c.headers, r.Header)
		switch r.URL.Path {
		case "/v1/metrics":
			var m colmetrics.ExportMetricsServiceRequest
			err = proto.Unmarshal(b, &m)
			c.metrics = append(c.metrics, &m)
		case "/v1/logs":
			var m collogs.ExportLogsServiceRequest
			err = proto.Unmarshal(b, &m)
			c.logs = append(c.logs, &m)
		case "/v1/traces":
			var m coltrace.ExportTraceServiceRequest
			err = proto.Unmarshal(b, &m)
			c.traces = append(c.traces, &m)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(c.Close)
	return c
}

func attrs(in []*common.KeyValue) map[string]string {
	out := map[string]string{}
	for _, kv := range in {
		switch v := kv.Value.Value.(type) {
		case *common.AnyValue_StringValue:
			out[kv.Key] = v.StringValue
		default:
			out[kv.Key] = fmt.Sprint(kv.Value.GetIntValue())
		}
	}
	return out
}

func options(l *lines) Options {
	return Options{Component: "hub", Version: "1.2.3", Attributes: []attribute.KeyValue{attribute.String("device_id", "desk1")}, Local: l.add}
}

// sdkGoroutines counts the goroutines that run the SDK's code.
func sdkGoroutines() (n int) {
	b := make([]byte, 1<<20)
	for _, g := range strings.Split(string(b[:runtime.Stack(b, true)]), "\n\n") {
		if strings.Contains(g, "go.opentelemetry.io/otel/sdk") {
			n++
		}
	}
	return n
}

func TestDisabled(t *testing.T) {
	clearEnv(t)
	c := newCollector(t)
	for name, env := range map[string]map[string]string{
		"no endpoint":      {"OTEL_RESOURCE_ATTRIBUTES": "site=home", "OTEL_EXPORTER_OTLP_HEADERS": "a=b"},
		"switched off":     {"OTEL_SDK_DISABLED": "true", "OTEL_EXPORTER_OTLP_ENDPOINT": c.URL},
		"no exporters":     {"OTEL_EXPORTER_OTLP_ENDPOINT": c.URL, "OTEL_METRICS_EXPORTER": "none", "OTEL_LOGS_EXPORTER": "none", "OTEL_TRACES_EXPORTER": "none"},
		"blank everything": {"OTEL_EXPORTER_OTLP_ENDPOINT": " "},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			before := sdkGoroutines()
			var l lines
			tel, stop := Setup(t.Context(), options(&l))
			tel.Log.Warn("WARNING: something", "uid", 1)
			n, _ := tel.Meter.Int64Counter("n")
			n.Add(t.Context(), 1)
			_, span := tel.Tracer.Start(t.Context(), "s")
			span.End()
			if span.IsRecording() || span.SpanContext().IsValid() {
				t.Error("there is a span")
			}
			h := http.NewServeMux()
			if got := tel.Handler(h, nil); got != http.Handler(h) {
				t.Error("the HTTP handler is wrapped")
			}
			if got := tel.Transport(http.DefaultTransport, nil); got != http.DefaultTransport {
				t.Error("the HTTP transport is wrapped")
			}
			if after := sdkGoroutines(); after > before {
				t.Errorf("%d goroutines of the SDK, %d before", after, before)
			}
			stop()
			if !slices.Equal(l.all, []string{"WARNING: something"}) {
				t.Errorf("local log = %q", l.all)
			}
		})
	}
	if len(c.headers) != 0 {
		t.Errorf("%d requests to the collector", len(c.headers))
	}
}

func TestExport(t *testing.T) {
	clearEnv(t)
	c := newCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", c.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-tenant=home")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "site=home,service.namespace=mine")
	var l lines
	tel, stop := Setup(t.Context(), options(&l))
	n, _ := tel.Meter.Int64Counter("snoopy.test")
	n.Add(t.Context(), 3, metric.WithAttributes(attribute.String("result", "ok")))
	ctx, span := tel.Tracer.Start(t.Context(), "work", trace.WithAttributes(attribute.String("snoopy.x", "y"), attribute.String("client.address", "192.0.2.1")))
	tel.Log.ErrorContext(ctx, "ERROR: open /home/someone/a.webm: no such file", "uid", 1000, LocalText("the local text"))
	span.SetStatus(codes.Error, "dial tcp 192.0.2.1:80: refused")
	span.End()
	stop()

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.metrics) != 1 || len(c.logs) != 1 || len(c.traces) != 1 {
		t.Fatalf("%d, %d, %d exports; local log %q", len(c.metrics), len(c.logs), len(c.traces), l.all)
	}
	host, _ := os.Hostname()
	for signal, got := range map[string]map[string]string{
		"metrics": attrs(c.metrics[0].ResourceMetrics[0].Resource.Attributes),
		"logs":    attrs(c.logs[0].ResourceLogs[0].Resource.Attributes),
		"traces":  attrs(c.traces[0].ResourceSpans[0].Resource.Attributes),
	} {
		for k, want := range map[string]string{
			"service.name": "snoopy-hub", "service.version": "1.2.3", "service.namespace": "mine", "site": "home",
			"host.name": host, "service.instance.id": host, "device_id": "desk1",
		} {
			if got[k] != want {
				t.Errorf("%s: resource %s = %q, want %q", signal, k, got[k], want)
			}
		}
	}
	m := c.metrics[0].ResourceMetrics[0].ScopeMetrics[0].Metrics[0]
	if p := m.GetSum().DataPoints[0]; m.Name != "snoopy.test" || p.GetAsInt() != 3 || attrs(p.Attributes)["result"] != "ok" {
		t.Errorf("metric = %v", m)
	}
	s := c.traces[0].ResourceSpans[0].ScopeSpans[0].Spans[0]
	if a := attrs(s.Attributes); s.Name != "work" || len(a) != 1 || a["snoopy.x"] != "y" || s.Status.Message != "dial tcp <address>: refused" {
		t.Errorf("span = %v", s)
	}
	r := c.logs[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if a := attrs(r.Attributes); r.SeverityText != "ERROR" || r.Body.GetStringValue() != "open a.webm: no such file" || a["uid"] != "1000" ||
		a["component"] != "hub" || len(a) != 2 || !bytes.Equal(r.TraceId, s.TraceId) {
		t.Errorf("log record = %v", r)
	}
	if got := c.headers[0].Get("X-Tenant"); got != "home" {
		t.Errorf("header = %q", got)
	}
	if want := "Telemetry enabled: sending metrics, logs, traces to the OpenTelemetry collector; logs are exported over OTLP to " +
		c.Listener.Addr().String() + "; the journal shows only start-up and failures"; !slices.Equal(l.all, []string{want}) {
		t.Errorf("local log = %q", l.all)
	}
}

// A collector that does not answer, or is not there, costs nothing but
// telemetry.
func TestCollectorAway(t *testing.T) {
	clearEnv(t)
	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer func() { close(release); hanging.Close() }()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	for name, url := range map[string]string{"hanging": hanging.URL, "down": "http://" + closed.Addr().String()} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)
			t.Setenv("OTEL_BLRP_SCHEDULE_DELAY", "1")
			t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "1")
			t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "50")
			var l lines
			began := time.Now()
			const timeout = 300 * time.Millisecond
			tel, stop := setup(t.Context(), options(&l), os.Getenv, timeout, stalled)
			n, _ := tel.Meter.Int64Counter("n")
			const many = 20000 // ten times what the queues hold
			for range many {
				ctx, span := tel.Tracer.Start(t.Context(), "s")
				tel.Log.InfoContext(ctx, "line")
				n.Add(ctx, 1)
				span.End()
			}
			if d := time.Since(began); d > 10*time.Second { // with the race detector
				t.Errorf("the component was held up for %s", d)
			}
			began = time.Now()
			stop()
			if d := time.Since(began); d > timeout+500*time.Millisecond {
				t.Errorf("stopping took %s", d)
			}
			if got := l.equal("line"); got != many {
				t.Errorf("%d of %d lines in the local log", got, many)
			}
			// Metrics may fail first, and have a line of their own then.
			if l.containing("cannot be delivered (logs)") != 1 || l.containing("cannot be delivered") > 2 || l.containing("telemetry: ") > 0 {
				t.Errorf("about the collector: %q", slices.DeleteFunc(slices.Clone(l.all), func(s string) bool { return s == "line" }))
			}
		})
	}
}

func TestReporterLogsOncePerSpell(t *testing.T) {
	var l lines
	r := &reporter{local: l.add, remote: func(string) {}}
	for range 2 {
		r.exported(traces, nil)
		for range 3 {
			r.exported(traces, errors.New("refused"))
			r.exported(metrics, errors.New("refused"))
		}
		r.exported(traces, nil)
		r.exported(metrics, nil)
	}
	for range 3 {
		r.Handle(errors.New("odd"))
	}
	if l.containing("cannot be delivered") != 2 || l.containing("delivered again") != 2 || l.containing("odd") != 1 || len(l.all) != 5 {
		t.Errorf("local log = %q", l.all)
	}
}

func TestSignals(t *testing.T) {
	all := []string{metrics, logs, traces}
	for name, tt := range map[string]struct {
		env      map[string]string
		want     []string
		problems int
	}{
		"nothing":            {nil, nil, 0},
		"one endpoint":       {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318"}, all, 0},
		"logs only":          {map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "https://logs.example.net/v1/logs"}, []string{logs}, 0},
		"no traces":          {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_TRACES_EXPORTER": "none"}, []string{metrics, logs}, 0},
		"disabled":           {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_SDK_DISABLED": "TRUE"}, nil, 0},
		"not disabled":       {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_SDK_DISABLED": "1"}, all, 0}, // as specified
		"protocol":           {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf"}, all, 0},
		"grpc":               {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"}, nil, 3},
		"grpc for one":       {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "grpc"}, []string{metrics, logs}, 1},
		"no scheme":          {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "user:hunter2@collector:4318"}, nil, 3},
		"unknown exporter":   {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_METRICS_EXPORTER": "prometheus"}, []string{logs, traces}, 1},
		"bad signal address": {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "/v1/logs"}, []string{metrics, traces}, 1},
	} {
		got, problems := signals(func(k string) string { return tt.env[k] })
		if !slices.Equal(got, tt.want) || len(problems) != tt.problems || strings.Contains(strings.Join(problems, ""), "hunter2") {
			t.Errorf("%s: %v, %q", name, got, problems)
		}
	}
}

func TestSampler(t *testing.T) {
	clearEnv(t)
	c := newCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", c.URL+"/v1/traces")
	for sampler, want := range map[string]bool{"": true, "always_off": false} {
		t.Setenv("OTEL_TRACES_SAMPLER", sampler)
		tel, stop := Setup(t.Context(), options(&lines{}))
		_, span := tel.Tracer.Start(t.Context(), "s")
		if span.SpanContext().IsSampled() != want {
			t.Errorf("sampler %q: sampled = %v", sampler, !want)
		}
		span.End()
		stop()
	}
}

func TestScrub(t *testing.T) {
	defer func(h string) { homeDir = h }(homeDir)
	homeDir = "/home/Some One"
	for in, want := range map[string]string{
		"nothing to see here":                                            "nothing to see here",
		"recorder 1.2.3 starting":                                        "recorder 1.2.3 starting",
		"at 15:04:05, 50% of 3m0s":                                       "at 15:04:05, 50% of 3m0s",
		"Started recording: /home/alex/.cache/snoopy/video/a.webm":       "Started recording: a.webm",
		"open /home/Some One/My Videos/a b.webm: permission denied":      "open a b.webm: permission denied",
		"remove /mnt/big disk/x.mp4: read-only file system":              "remove x.mp4: read-only file system",
		`Get "http://192.0.2.7:8000/sse/image": dial tcp 192.0.2.7:8000`: `Get "<url>": dial tcp <address>`,
		"TLS handshake error from 192.0.2.7:51234: EOF":                  "TLS handshake error from <address>: EOF",
		"refused a sign-in from fe80::1%eth0.":                           "refused a sign-in from <address>.",
		"listening on [2001:db8::1]:443":                                 "listening on <address>",
		"listening on [::]:443, 0.0.0.0:80":                              "listening on <address>, <address>",
		"https://someone:secret@example.net/x?token=1 failed":            "<url> failed",
		"std::string and a:b:c":                                          "std::string and a:b:c",
		"org.gnome.desktop.lockdown disable-save-to-disk":                "org.gnome.desktop.lockdown disable-save-to-disk",
		"SHA-256 fingerprint AB:CD:EF:01:23:45:67:89:AB:CD:EF:01":        "SHA-256 fingerprint AB:CD:EF:01:23:45:67:89:AB:CD:EF:01",
	} {
		if got := scrub(in); got != want {
			t.Errorf("scrub(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCaptureStdLog(t *testing.T) {
	var l lines
	tel, _ := New(t.Context(), options(&l), Parts{})
	out := log.Writer()
	restore := tel.CaptureStdLog()
	log.Printf("http: something from a library")
	restore()
	if !slices.Equal(l.all, []string{"http: something from a library"}) || log.Writer() != out {
		t.Errorf("local log = %q", l.all)
	}
}

func TestTraced(t *testing.T) {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	if Traced(r) {
		t.Error("traced without a header")
	}
	r.Header.Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	if !Traced(r) {
		t.Error("not traced with a header")
	}
}
