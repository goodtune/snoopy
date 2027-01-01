package heartbeat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"snoopy/internal/telemetry/telemetrytest"
)

func TestHeartbeatTelemetry(t *testing.T) {
	rec := telemetrytest.New(t, "attest")
	parents := make(chan string, 10)
	status := http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parents <- r.Header.Get("traceparent")
		w.WriteHeader(status)
	}))
	client := srv.Client()
	client.Transport = rec.Transport(client.Transport, nil)
	s := New(Config{URL: srv.URL, Client: client, Interval: time.Hour, Telemetry: rec.Telemetry})
	for _, tt := range []struct {
		status int
		result string
	}{{http.StatusNoContent, "ok"}, {http.StatusForbidden, "rejected"}, {http.StatusBadGateway, "failed"}, {http.StatusTeapot, "error"}, {0, "failed"}} {
		if status = tt.status; status == 0 {
			srv.Close()
		}
		before := len(rec.Spans("snoopy.attest.heartbeat"))
		s.report(context.Background(), Report{State: "recording"})
		spans := rec.Spans("snoopy.attest.heartbeat")
		if len(spans) != before+1 {
			t.Fatalf("%d spans", len(spans))
		}
		span := spans[before]
		if got := telemetrytest.Attr(span, "snoopy.attest.heartbeat.result"); got != tt.result || (span.Status().Code == codes.Error) != (tt.result != "ok") {
			t.Errorf("HTTP %d: result %q, status %v", tt.status, got, span.Status())
		}
		if strings.Contains(span.Status().Description, "127.0.0.1") {
			t.Errorf("address in %q", span.Status().Description)
		}
		if tt.status != 0 {
			if p := <-parents; !strings.Contains(p, span.SpanContext().TraceID().String()) {
				t.Errorf("traceparent = %q, want trace %s", p, span.SpanContext().TraceID())
			}
		}
	}
	rec.Want(1, "snoopy.attest.heartbeats", attribute.String("result", "ok"))
	rec.Want(1, "snoopy.attest.heartbeats", attribute.String("result", "rejected"))
	rec.Want(2, "snoopy.attest.heartbeats", attribute.String("result", "failed"))
}
