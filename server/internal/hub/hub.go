package hub

import (
	"context"
	"errors"
	"fmt"
	stdlog "log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"snoopy/internal/acmecert"
	"snoopy/internal/digest"
	"snoopy/internal/hub/discovery"
	"snoopy/internal/hub/registry"
	"snoopy/internal/hub/upstream"
	"snoopy/internal/hub/web"
	"snoopy/internal/telemetry"
)

// Options are the inputs of Run besides the configuration.
type Options struct {
	// Version is the program's, for clients of its MCP server.
	Version string
	// Telemetry is required; telemetry.Nop only logs.
	Telemetry *telemetry.Telemetry
	// Browser discovers services; nil means Avahi on the system bus.
	Browser discovery.Browser
	// Hup delivers SIGHUP (reload the TLS certificate); may be nil.
	Hup <-chan os.Signal
	// Ready, if set, is called with the bound listener addresses (app
	// first, then the redirect listener if any) once serving.
	Ready func(app net.Addr, redirect net.Addr)
	// CertCheckInterval is how often user-supplied certificate files are
	// checked for changes (default 30s).
	CertCheckInterval time.Duration
}

const shutdownGrace = 5 * time.Second

// Run serves until ctx is done (nil error) or a listener fails.
func Run(ctx context.Context, c Config, o Options) error {
	tel, log := o.Telemetry, o.Telemetry.Log
	// Background goroutines stop (cancel) before Run waits for them (wg),
	// also on an early error return.
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if c.User == "" {
		log.Warn("Warning: no -user/-password set: anyone who can reach the hub can watch every screen")
	}

	// Registry, health probes, discovery and upstream streams.
	reg := registry.New(nil, log)
	client := registry.NewHTTPClient(5*time.Second, 10*time.Second)
	client.Transport = &digest.Transport{Base: client.Transport, Login: func(server string) (string, string, bool) {
		return findLogin(c.CameraLogins, reg.List(), server)
	}}
	// Outside of the sign-in, which may take two requests.
	client.Transport = tel.Transport(client.Transport, func(r *http.Request) bool { return r.URL.Path == "/sse/image" })
	prober := &registry.Prober{Reg: reg, Client: client, Interval: c.ProbeInterval, Timeout: min(c.ProbeInterval, 5*time.Second)}
	frames := upstream.New(reg.Get, client, log)
	frames.OnDrop = prober.Poke
	frames.Tracer = tel.Tracer
	var viewers atomic.Int64
	in := newInstruments(tel, reg, viewers.Load)
	frames.OnReconnect = func() { in.reconnects.Add(ctx, 1) }
	prober.OnFailure = func() { in.probeFailures.Add(ctx, 1) }
	reg.AddStatic(c.Static)
	for _, s := range c.Static {
		log.Info(fmt.Sprintf("Static entry %q at %s (port %d)", s.Name, s.Host, s.Port))
	}

	goRun := func(f func()) {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	follow := logChanges(reg, log) // before anything can change
	goRun(func() { follow(ctx) })
	goRun(func() { prober.Run(ctx) })
	goRun(func() { frames.Follow(ctx, reg) })
	goRun(func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				reg.Sweep()
			}
		}
	})
	browser := o.Browser
	if browser == nil {
		browser = discovery.NewAvahi(log)
	}
	goRun(func() { discovery.Supervise(ctx, browser, reg.Apply, log, time.Second, time.Minute) })

	// Web listeners.
	var archives http.Handler
	if c.MCPToken != "" {
		archives = newArchives(c, o.Version, reg, tel, in)
		log.Info("The archives of the cameras are served as an MCP server at /mcp to whoever has its token")
	}
	appHandler := web.New(web.Options{
		Registry: reg, Frames: frames, User: c.User, Password: c.Password,
		Telemetry: tel, Viewers: &viewers, Archives: archives,
		HSTS: !c.PlainHTTP && (c.TLSCert != "" || c.ACMEDirectory != ""),
	})
	var appSrv, redirSrv *http.Server
	var issuer *acmecert.Issuer
	var src *certSource // nil with -plain-http
	var appLn, redirLn net.Listener
	var err error

	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	newServer := func(h http.Handler) *http.Server {
		return &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    32 << 10,
			// No ReadTimeout or WriteTimeout: they would cut event streams
			// (an expired read deadline cancels the request context). The
			// app only serves GETs, and the handler bounds the write time of
			// every response that is not a stream.
			ErrorLog:    stdlog.New(serverLog(log), "", 0),
			BaseContext: func(net.Listener) context.Context { return baseCtx },
		}
	}

	if c.PlainHTTP {
		appLn, err = net.Listen("tcp", net.JoinHostPort(c.Addr, strconv.Itoa(c.HTTPPort)))
		if err != nil {
			return err
		}
		appSrv = newServer(appHandler)
		log.Info(fmt.Sprintf("Serving the hub over plain HTTP on %s (expecting a TLS-terminating reverse proxy)", appLn.Addr()))
	} else {
		selfSigned := func() (*certSource, error) {
			names, ips := localNames()
			cert, created, err := loadOrCreateSelfSigned(c.StateDir, names, ips, time.Now())
			if err != nil {
				return nil, fmt.Errorf("self-signed certificate in %s: %w", c.StateDir, err)
			}
			verb := "Using"
			if created {
				verb = "Generated"
			}
			log.Info(fmt.Sprintf("%s self-signed TLS certificate %s for %s (SHA-256 fingerprint %s); browsers will warn until you trust it, see docs/hub.md",
				verb, c.StateDir+"/"+selfCertFile, strings.Join(names, ", "), Fingerprint(cert.Certificate[0])))
			return &certSource{cert: cert}, nil
		}
		if c.TLSCert != "" {
			src, err = newFileCertSource(c.TLSCert, c.TLSKey, log)
			if err != nil {
				return err
			}
			interval := o.CertCheckInterval
			if interval <= 0 {
				interval = 30 * time.Second
			}
			goRun(func() { src.watch(ctx, interval, o.Hup) })
			log.Info(fmt.Sprintf("Using TLS certificate %s (SHA-256 %s)", c.TLSCert, Fingerprint(src.cert.Certificate[0])))
		} else if c.ACMEDirectory != "" {
			issuer, err = acmecert.New(acmecert.Config{
				DirectoryURL: c.ACMEDirectory, Domains: c.ACMEDomains, Email: c.ACMEEmail,
				Dir: filepath.Join(c.StateDir, "acme"), Log: log,
			})
			if err != nil {
				return err
			}
			if cert := issuer.Certificate(); cert != nil {
				src = &certSource{cert: cert}
				log.Info(fmt.Sprintf("Using ACME certificate for %s (SHA-256 %s)", strings.Join(c.ACMEDomains, ", "), Fingerprint(cert.Certificate[0])))
			} else {
				log.Info(fmt.Sprintf("No ACME certificate for %s yet: serving a self-signed one until %s issues it", strings.Join(c.ACMEDomains, ", "), c.ACMEDirectory))
				if src, err = selfSigned(); err != nil {
					return err
				}
			}
			if c.HTTPPort != 80 {
				log.Warn(fmt.Sprintf("Warning: ACME http-01 challenges are answered on port %d, but the CA connects to port 80: forward port 80 here", c.HTTPPort))
			}
		} else {
			if src, err = selfSigned(); err != nil {
				return err
			}
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(c.Addr, strconv.Itoa(c.HTTPSPort)))
		if err != nil {
			return err
		}
		appSrv = newServer(appHandler)
		appSrv.TLSConfig = tlsConfig(src.get)
		appLn = ln
		log.Info(fmt.Sprintf("Serving the hub over HTTPS on %s", ln.Addr()))
		if c.HTTPPort != 0 {
			redirLn, err = net.Listen("tcp", net.JoinHostPort(c.Addr, strconv.Itoa(c.HTTPPort)))
			if err != nil {
				_ = ln.Close()
				return err
			}
			redir := RedirectHandler(c.HTTPSPort)
			if issuer != nil {
				redir = issuer.HTTPHandler(redir)
			}
			redirSrv = newServer(redir)
			log.Info(fmt.Sprintf("Redirecting HTTP on %s to HTTPS", redirLn.Addr()))
		}
	}

	errc := make(chan error, 2)
	go func() {
		var err error
		if appSrv.TLSConfig != nil {
			err = appSrv.ServeTLS(appLn, "", "")
		} else {
			err = appSrv.Serve(appLn)
		}
		errc <- err
	}()
	if redirSrv != nil {
		go func() { errc <- redirSrv.Serve(redirLn) }()
	}
	if issuer != nil {
		// After the HTTP listener is serving, so challenges can be answered.
		goRun(func() { issuer.Run(ctx, src.set) })
	}
	if o.Ready != nil {
		var ra net.Addr
		if redirLn != nil {
			ra = redirLn.Addr()
		}
		o.Ready(appLn.Addr(), ra)
	}

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	}
	cancel()
	cancelBase() // ends event streams so Shutdown does not wait for them
	sctx, scancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer scancel()
	for _, s := range []*http.Server{appSrv, redirSrv} {
		if s != nil {
			if err := s.Shutdown(sctx); err != nil {
				_ = s.Close()
			}
		}
	}
	return runErr
}

// RedirectHandler redirects every request to the same host and path over
// HTTPS on httpsPort.
func RedirectHandler(httpsPort int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
		if !registry.ValidHost(host) || strings.Contains(host, "%") {
			http.Error(w, "invalid Host header", http.StatusBadRequest)
			return
		}
		if httpsPort != 443 {
			host = net.JoinHostPort(host, strconv.Itoa(httpsPort))
		} else if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		w.Header().Set("Content-Security-Policy", web.ContentSecurityPolicy)
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusMovedPermanently)
	})
}

// logChanges returns a function that logs services appearing, disappearing and
// changing state until its context is done: every change from now on, also
// those from before it is called.
func logChanges(reg *registry.Registry, log *slog.Logger) func(context.Context) {
	ch, cancel := reg.Subscribe(1024)
	return func(ctx context.Context) {
		for ctx.Err() == nil {
			logFrom(ctx, ch, log)
			cancel()
			ch, cancel = reg.Subscribe(1024)
		}
		cancel()
	}
}

func logFrom(ctx context.Context, ch <-chan registry.Change, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case c, ok := <-ch:
			if !ok {
				return
			}
			s := c.Service
			switch c.Kind {
			case registry.Added:
				state := "offline"
				if s.Online {
					state = "online"
				}
				log.Info(fmt.Sprintf("Service %q (%s, %s, %s) added, %s", s.Name, s.Host, s.DialAddr(), s.Source, state), "desktop", s.Name)
			case registry.Removed:
				log.Info(fmt.Sprintf("Service %q (%s) removed", s.Name, s.Host), "desktop", s.Name)
			case registry.Online, registry.Offline:
				log.Info(fmt.Sprintf("Service %q (%s) is %s", s.Name, s.Host, c.Kind), "desktop", s.Name)
			}
		}
	}
}

// serverLog forwards net/http's error log, minus TLS handshake failures:
// every browser that has not trusted the self-signed certificate yet causes
// one.
func serverLog(log *slog.Logger) telemetry.LineWriter {
	return func(line string) {
		if !strings.Contains(line, "TLS handshake error") {
			log.Warn(line)
		}
	}
}
