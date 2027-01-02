package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"snoopy/internal/archive"
	"snoopy/internal/digest"
	"snoopy/internal/hub/registry"
	"snoopy/internal/telemetry"
)

// ArchiveToken opens the archive of one desktop's snoopy-camera.
type ArchiveToken struct {
	Desktop string // its name or host, or "*" for any other
	Token   string
}

// parseArchiveTokens reads name=token,... Errors never contain a token.
func parseArchiveTokens(s string) ([]ArchiveToken, error) {
	var out []ArchiveToken
	for i, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		desktop, token, ok := strings.Cut(f, "=")
		desktop, token = strings.TrimSpace(desktop), strings.TrimSpace(token)
		if !ok || desktop == "" {
			return nil, fmt.Errorf("entry %d is not name=token", i+1)
		}
		if err := archive.CheckToken(token); err != nil {
			return nil, fmt.Errorf("the token in entry %d %w", i+1, err)
		}
		out = append(out, ArchiveToken{desktop, token})
	}
	return out, nil
}

// asLogins makes sign-ins of them, which are found in the same way.
func asLogins(tokens []ArchiveToken) []CameraLogin {
	out := make([]CameraLogin, len(tokens))
	for i, t := range tokens {
		out[i] = CameraLogin{Desktop: t.Desktop, User: archive.User, Password: t.Token}
	}
	return out
}

// archives answers for the archives of all cameras: over MCP, and the
// addresses of videos that it gives out.
type archives struct {
	token  string
	logins []CameraLogin
	reg    *registry.Registry
	client *http.Client
	links  *archive.Links
	in     *instruments
	tel    *telemetry.Telemetry

	mu      sync.Mutex
	refused time.Time // when it was last logged
}

// maxHubClip is only a bound; each camera has its own limit.
const maxHubClip = 24 * time.Hour

// newArchives returns the handler for archive.MCPPath and
// archive.DownloadPath, which checks who is asking by itself.
func newArchives(c Config, version string, reg *registry.Registry, tel *telemetry.Telemetry, in *instruments) http.Handler {
	a := &archives{token: c.MCPToken, logins: asLogins(c.ArchiveTokens), reg: reg, links: archive.NewLinks(), in: in, tel: tel}
	// To cut an hour of video, or to ask a remote model, takes a while.
	a.client = registry.NewHTTPClient(5*time.Second, 90*time.Second)
	a.client.Transport = &digest.Transport{Base: a.client.Transport, Login: func(server string) (string, string, bool) {
		return findLogin(a.logins, reg.List(), server)
	}}
	a.client.Transport = tel.Transport(a.client.Transport, nil)
	tools := (&archive.MCP{Version: version, Cameras: a.cameras, MaxClip: maxHubClip, Links: a.links, Failed: a.failed}).
		Handler(func(r *http.Request) string {
			if r.TLS != nil || c.PlainHTTP && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
				return "https"
			}
			return "http"
		})
	via := func(r *http.Request, s string) *http.Request {
		address, _, _ := net.SplitHostPort(r.RemoteAddr)
		return r.WithContext(archive.WithCaller(r.Context(), archive.Caller{Address: address, Via: s}))
	}
	mux := http.NewServeMux() // names the routes for telemetry
	mux.HandleFunc(archive.MCPPath, func(w http.ResponseWriter, r *http.Request) {
		if !archive.Bearer(r, a.token) {
			a.refuse(w, r)
			return
		}
		tools.ServeHTTP(w, via(r, "mcp"))
	})
	mux.HandleFunc(archive.DownloadPath, func(w http.ResponseWriter, r *http.Request) { // has a signature
		a.links.Download(w, via(r, "link"), func(_ context.Context, id string) (*archive.Handler, error) {
			s, ok := reg.Get(id)
			if !ok {
				return nil, archive.Errorf(http.StatusNotFound, "that camera is not there any more")
			}
			c := a.camera(s, reg.List())
			if c.Archive == nil {
				return nil, archive.Errorf(http.StatusForbidden, "the archive of %s is not open to this server", c.Name)
			}
			return &archive.Handler{Archive: c.Archive, MaxClip: maxHubClip, Failed: a.failed}, nil
		})
	})
	return mux
}

func (a *archives) cameras() []archive.Camera {
	known := a.reg.List()
	out := make([]archive.Camera, len(known))
	for i, s := range known {
		out[i] = a.camera(s, known)
	}
	return out
}

func (a *archives) camera(s registry.Service, known []registry.Service) archive.Camera {
	c := archive.Camera{ID: s.ID, Name: s.Name, Version: s.Version, Online: s.Online}
	if _, _, ok := findLogin(a.logins, known, s.DialAddr()); ok {
		c.Archive = archive.Watched(&archive.Client{Name: s.Name, URL: s.URL, HTTP: a.client},
			func(ctx context.Context, e archive.Event) { a.asked(ctx, s.Name, e) })
	}
	return c
}

// asked logs who asked for which time of whose screen, and counts it.
func (a *archives) asked(ctx context.Context, desktop string, e archive.Event) {
	result := archive.Result(e.Err)
	a.in.archiveRequests.Add(ctx, 1, archiveAttributes(e.Operation, e.Via, result))
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("snoopy.archive.operation", e.Operation), attribute.String("snoopy.archive.result", result))
	span := archive.FormatTime(e.From)
	if e.To != e.From {
		span += " to " + archive.FormatTime(e.To)
	}
	text := fmt.Sprintf("archive: %s of %q for %s over %s: %s", e.Operation, desktop, span, e.Via, result)
	who := "everybody"
	if e.User != "" {
		who = fmt.Sprintf("%q", e.User)
	}
	a.tel.Log.InfoContext(ctx, text, "desktop", desktop, telemetry.LocalText("%s (of %s, asked by %s)", text, who, e.Address))
}

func (a *archives) failed(ctx context.Context, err error) {
	if !errors.Is(err, context.Canceled) {
		a.tel.Log.WarnContext(ctx, fmt.Sprintf("archive: %v", err))
	}
}

// refuse asks for the token, and logs a wrong one at most once a minute.
func (a *archives) refuse(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		a.mu.Lock()
		now := time.Now()
		tell := now.Sub(a.refused) > time.Minute
		if tell {
			a.refused = now
		}
		a.mu.Unlock()
		if tell {
			const text = "refused a sign-in to the MCP server"
			a.tel.Log.WarnContext(r.Context(), text, telemetry.LocalText("%s from %s", text, r.RemoteAddr))
		}
	}
	archive.Private(w)
	w.Header().Set("WWW-Authenticate", `Bearer realm="snoopy-hub archive"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}
