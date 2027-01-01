package telemetry

import (
	"context"
	"fmt"
	stdlog "log"
	"log/slog"
	"strings"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/log"
)

// Every line has a message that reads on its own, because that is all the
// local log shows when it is used, and attributes for the collector: component always, and
// where known user, uid, session, device_id, desktop and recording (the file's
// base name).

// localText is the value of the attribute that LocalText returns.
type localText string

// LocalText replaces the message in the local log. It is for messages with
// details that the collector must not get and that scrub cannot recognise.
func LocalText(format string, args ...any) slog.Attr {
	return slog.Any("local", localText(fmt.Sprintf(format, args...)))
}

// AlsoLocal marks a line that the local log shows even while logs go to the
// collector: why the component ends with an error, and what is wrong with its
// configuration.
var AlsoLocal = slog.Any("local", alsoLocal{})

type alsoLocal struct{}

func isAlsoLocal(a slog.Attr) bool {
	if a.Value.Kind() != slog.KindAny {
		return false
	}
	_, ok := a.Value.Any().(alsoLocal)
	return ok
}

func asLocal(a slog.Attr) (string, bool) {
	if a.Value.Kind() != slog.KindAny {
		return "", false
	}
	t, ok := a.Value.Any().(localText)
	return string(t), ok
}

// Logf returns a logger that hands each message to a printf-like function,
// such as testing.T.Logf.
func Logf(logf func(format string, args ...any)) *slog.Logger {
	return slog.New(localHandler{func(line string) { logf("%s", line) }})
}

// localHandler writes messages, without their attributes, for the operator.
type localHandler struct{ write func(line string) }

func (h localHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (h localHandler) Handle(_ context.Context, r slog.Record) error {
	line, _ := localLine(r)
	h.write(line)
	return nil
}

// localLine returns what the local log shows of r, and whether it has to.
func localLine(r slog.Record) (line string, also bool) {
	line = r.Message
	r.Attrs(func(a slog.Attr) bool {
		if t, ok := asLocal(a); ok {
			line = t
		}
		also = also || isAlsoLocal(a)
		return true
	})
	return line, also
}

func (h localHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h localHandler) WithGroup(string) slog.Handler      { return h }

// remoteHandler sends records to the collector, scrubbed.
type remoteHandler struct{ slog.Handler }

func newRemote(component string, p log.LoggerProvider) slog.Handler {
	return remoteHandler{otelslog.NewHandler("snoopy/"+component, otelslog.WithLoggerProvider(p))}
}

// Some messages carry their severity for the local log, which has no other
// place for it.
var severityPrefix = strings.NewReplacer("WARNING: ", "", "Warning: ", "", "ERROR: ", "")

func (h remoteHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, scrub(severityPrefix.Replace(r.Message)), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if _, local := asLocal(a); !local && !isAlsoLocal(a) {
			out.AddAttrs(scrubAttr(a))
		}
		return true
	})
	return h.Handler.Handle(ctx, out)
}

func (h remoteHandler) WithAttrs(as []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(as))
	for i, a := range as {
		out[i] = scrubAttr(a)
	}
	return remoteHandler{h.Handler.WithAttrs(out)}
}

func (h remoteHandler) WithGroup(name string) slog.Handler {
	return remoteHandler{h.Handler.WithGroup(name)}
}

func scrubAttr(a slog.Attr) slog.Attr {
	switch v := a.Value.Resolve(); v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, scrub(v.String()))
	case slog.KindAny: // errors, slices
		return slog.String(a.Key, scrub(fmt.Sprint(v.Any())))
	case slog.KindGroup:
		var in []any
		for _, g := range v.Group() {
			in = append(in, scrubAttr(g))
		}
		return slog.Group(a.Key, in...)
	default:
		return a
	}
}

// exportHandler sends every record to the collector. The local log gets only
// what to decides.
type exportHandler struct {
	to     *reporter
	remote slog.Handler
}

func (h exportHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (h exportHandler) Handle(ctx context.Context, r slog.Record) error {
	line, also := localLine(r)
	h.to.line(line, r.Time, also) // first: it may be exported at once
	return h.remote.Handle(ctx, r)
}

func (h exportHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return exportHandler{h.to, h.remote.WithAttrs(as)}
}

func (h exportHandler) WithGroup(name string) slog.Handler {
	return exportHandler{h.to, h.remote.WithGroup(name)}
}

// CaptureStdLog sends what libraries write with package log (net/http and
// gortsplib do) through t as warnings. Options.Local must not use the standard
// logger itself. The returned function undoes it.
func (t *Telemetry) CaptureStdLog() (restore func()) {
	out, flags, prefix := stdlog.Writer(), stdlog.Flags(), stdlog.Prefix()
	stdlog.SetFlags(0)
	stdlog.SetPrefix("")
	stdlog.SetOutput(LineWriter(func(line string) { t.Log.Warn(line) }))
	return func() {
		stdlog.SetOutput(out)
		stdlog.SetFlags(flags)
		stdlog.SetPrefix(prefix)
	}
}

// LineWriter is the output of a standard logger that hands on its lines.
type LineWriter func(line string)

func (w LineWriter) Write(p []byte) (int, error) {
	w(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
