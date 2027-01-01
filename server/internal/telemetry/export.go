package telemetry

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// stalled is how long an export of logs may take until the collector counts as
// away. The exporter itself gives up later, and may be told to wait for long.
const stalled = 5 * time.Second

// reporter knows whether the collector gets what it is sent. It logs export
// problems, once per spell, and only locally: through the telemetry log they
// would cause more of themselves.
//
// It also decides which log lines are written to the local log. Those that the
// collector has confirmed are not. Each line is held here until then, and if
// that does not happen it is written after all, as is every further line until
// an export succeeds. So no line is lost while the collector is away.
type reporter struct {
	local   func(string)
	remote  func(string) // one line to the collector only; nil without logs
	queue   int          // how many lines the SDK's queue has room for
	stalled time.Duration

	mu      sync.Mutex
	failing map[string]bool // by signal, without logs
	told    bool            // that one of these fails
	last    string          // other error
	direct  bool            // lines are written locally: logs fail, or have ended
	held    []heldLine
	ending  bool
	ended   bool
}

type heldLine struct {
	at   int64 // the record's timestamp, by which an export is matched
	text string
}

// line takes the local text of a record that is about to be sent. With also it
// is written locally in any case.
func (r *reporter) line(text string, at time.Time, also bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.direct || also {
		r.local(text)
		return
	}
	r.held = append(r.held, heldLine{at.UnixNano(), text})
	if len(r.held) > r.queue { // the SDK drops the oldest now
		r.logsFailed(errors.New("the queue is full"))
	}
}

// logsFailed starts a spell in which the local log has every line. r.mu is held.
func (r *reporter) logsFailed(err error) {
	if r.direct {
		return
	}
	r.direct = true
	r.told = false // this says it all
	r.local(fmt.Sprintf("WARNING: telemetry cannot be delivered (logs); log lines are written here until the collector is back, and nothing else is affected: %v", err))
	r.release()
}

// release writes the lines that were held. r.mu is held.
func (r *reporter) release() {
	for _, l := range r.held {
		r.local(l.text)
	}
	r.held = nil
}

// logsDelivered notes that the collector has these records. r.mu is held.
func (r *reporter) logsDelivered(records []sdklog.Record) {
	if r.ended {
		return
	}
	if r.direct {
		r.direct = false
		if !r.ending {
			const text = "Logs are delivered to the collector again; what it has missed is in the local log, before this line"
			r.local(text)
			r.remote(text)
		}
		return
	}
	n := make(map[int64]int, len(records))
	for _, rec := range records {
		n[rec.Timestamp().UnixNano()]++
	}
	r.held = slices.DeleteFunc(r.held, func(l heldLine) bool {
		if n[l.at] == 0 {
			return false
		}
		n[l.at]--
		return true
	})
}

// end makes r say nothing about what the shutdown itself cuts off. It reports
// whether the collector is away.
func (r *reporter) end() (away bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ending = true
	return r.direct || len(r.failing) > 0
}

// close is for after the shutdown: what was not delivered by now, and every
// further line, is written locally.
func (r *reporter) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.held) > 0 {
		r.logsFailed(errors.New("the component has ended"))
	}
	r.direct, r.ended = true, true
}

// exported notes the outcome of an export of metrics or traces. The error
// stops here: the SDK would hand it to Handle as well.
func (r *reporter) exported(signal string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		if delete(r.failing, signal); r.told && len(r.failing) == 0 {
			r.told = false
			r.local("Telemetry is being delivered again")
		}
		return
	}
	if r.failing == nil {
		r.failing = map[string]bool{}
	}
	r.failing[signal] = true
	if !r.told && !r.direct && !r.ending {
		r.told = true
		r.local(fmt.Sprintf("WARNING: telemetry cannot be delivered (%s); it is dropped until the collector is back, and nothing else is affected: %v",
			signal, err))
	}
}

// Handle implements otel.ErrorHandler for everything that is not an export.
func (r *reporter) Handle(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if msg := err.Error(); msg != r.last && !r.ending {
		r.last = msg
		r.local("WARNING: telemetry: " + msg)
	}
}

type reportMetrics struct {
	sdkmetric.Exporter
	to *reporter
}

func (e reportMetrics) Export(ctx context.Context, m *metricdata.ResourceMetrics) error {
	e.to.exported(metrics, e.Exporter.Export(ctx, m))
	return nil
}

type reportLogs struct {
	sdklog.Exporter
	to *reporter
}

func (e reportLogs) Export(ctx context.Context, r []sdklog.Record) error {
	if len(r) == 0 {
		return nil
	}
	over := false // guarded by e.to.mu
	watch := time.AfterFunc(e.to.stalled, func() {
		e.to.mu.Lock()
		defer e.to.mu.Unlock()
		if !over {
			e.to.logsFailed(fmt.Errorf("no answer for %s", e.to.stalled))
		}
	})
	err := e.Exporter.Export(ctx, r)
	watch.Stop()
	e.to.mu.Lock()
	defer e.to.mu.Unlock()
	over = true
	if err != nil {
		e.to.logsFailed(err)
	} else {
		e.to.logsDelivered(r)
	}
	return nil
}

type reportTraces struct {
	sdktrace.SpanExporter
	to *reporter
}

func (e reportTraces) ExportSpans(ctx context.Context, s []sdktrace.ReadOnlySpan) error {
	if len(s) > 0 {
		e.to.exported(traces, e.SpanExporter.ExportSpans(ctx, s))
	}
	return nil
}
