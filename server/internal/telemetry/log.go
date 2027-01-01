package telemetry

import (
	"context"
	"errors"
	"fmt"
	stdlog "log"
	"log/slog"
	"strings"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/log"
)

// Every line has a message that reads on its own, because that is all the
// local log shows, and attributes for the collector: component always, and
// where known user, uid, session, device_id, desktop and recording (the file's
// base name).

// localText is the value of the attribute that LocalText returns.
type localText string

// LocalText replaces the message in the local log. It is for messages with
// details that the collector must not get and that scrub cannot recognise.
func LocalText(format string, args ...any) slog.Attr {
	return slog.Any("local", localText(fmt.Sprintf(format, args...)))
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
	line := r.Message
	r.Attrs(func(a slog.Attr) bool {
		if t, ok := asLocal(a); ok {
			line = t
		}
		return true
	})
	h.write(line)
	return nil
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
		if _, local := asLocal(a); !local {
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

// fanout writes every record to both.
type fanout struct{ local, remote slog.Handler }

func (f fanout) Enabled(ctx context.Context, l slog.Level) bool { return f.local.Enabled(ctx, l) }

func (f fanout) Handle(ctx context.Context, r slog.Record) error {
	return errors.Join(f.local.Handle(ctx, r.Clone()), f.remote.Handle(ctx, r))
}

func (f fanout) WithAttrs(as []slog.Attr) slog.Handler {
	return fanout{f.local.WithAttrs(as), f.remote.WithAttrs(as)}
}

func (f fanout) WithGroup(name string) slog.Handler {
	return fanout{f.local.WithGroup(name), f.remote.WithGroup(name)}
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
