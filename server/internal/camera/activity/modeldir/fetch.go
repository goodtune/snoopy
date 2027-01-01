package modeldir

import (
	"context"
	"crypto/tls"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"snoopy/internal/camera/activity"
)

// Package is a model that Fetch can get: pinned files, and how to import them.
type Package struct {
	Title     string // what it is, for people
	Copyright string
	LicenseAt string
	Base      string // URL that the files' names are appended to
	Page      string // URL for people
	Files     []Remote
	// Spec returns what to import once the files are in dir.
	Spec func(dir string) Spec
}

// Remote is a file to download. Its name in a directory is the last part of
// Path.
type Remote struct {
	Path   string
	Size   int64
	SHA256 string
}

func (r Remote) name() string { return filepath.Base(r.Path) }

// Size is how much there is to download.
func (p *Package) Size() (n int64) {
	for _, f := range p.Files {
		n += f.Size
	}
	return n
}

//go:embed TinyCLIP-LICENSE.txt
var tinyCLIPLicense []byte

// The repository that the files of TinyCLIP come from: an ONNX export of
// wkcn/TinyCLIP-ViT-40M-32-Text-19M-LAION400M, the authors' own.
const (
	tinyCLIPRepository = "https://huggingface.co/onnx-community/TinyCLIP-ViT-40M-32-Text-19M-LAION400M-ONNX"
	tinyCLIPRevision   = "737108a175dc6c043d9e64cf738baa91a272f7cb"
)

// TinyCLIP is the supported model.
func TinyCLIP() *Package {
	return &Package{
		Title:     "TinyCLIP ViT-40M/32 (Text-19M, LAION-400M)",
		Copyright: "Copyright (c) Microsoft Corporation",
		LicenseAt: "https://github.com/microsoft/Cream/blob/main/TinyCLIP/LICENSE",
		Base:      tinyCLIPRepository + "/resolve/" + tinyCLIPRevision + "/",
		Page:      tinyCLIPRepository + "/tree/" + tinyCLIPRevision,
		Files: []Remote{
			{"onnx/model.onnx", 337222823, "893cc6ae59654fb23d22747d3af35442bab5ed995a493834f65a58fc4af4cf84"},
			{"tokenizer.json", 3642073, "6d9109cc838977f3ca94a379eec36aecc7c807e1785cd729660ca2fc0171fb35"},
		},
		Spec: func(dir string) Spec {
			model := filepath.Join(dir, "model.onnx") // has both encoders
			return Spec{
				Name: "TinyCLIP ViT-40M/32", License: "MIT", LicenseText: tinyCLIPLicense,
				Source: activity.Fetched, Repository: tinyCLIPRepository, Revision: tinyCLIPRevision,
				Vision: model, Text: model, Tokenizer: filepath.Join(dir, "tokenizer.json"),
				Size: 224, Interpolation: activity.Bicubic, Crop: activity.Center,
				Mean:       &[3]float32{0.48145466, 0.4578275, 0.40821073},
				Std:        &[3]float32{0.26862954, 0.26130258, 0.27577711},
				LogitScale: 50.00432, // the limits are activity.DefaultLimits
			}
		},
	}
}

// Fetcher downloads files over HTTPS.
type Fetcher struct {
	TLS      *tls.Config                     // nil: the system's certificates
	Backoff  func(attempt int) time.Duration // before trying again, from 1
	Stall    time.Duration                   // give up on a connection that is silent for this long
	Progress func(name string, done, size int64)
}

// attempts is how often a download is tried.
const attempts = 5

// errFinal marks errors that trying again cannot help.
type errFinal struct{ error }

func (e errFinal) Unwrap() error { return e.error }

// NewFetcher returns one with the usual patience.
func NewFetcher() *Fetcher {
	return &Fetcher{
		Backoff: func(n int) time.Duration { return time.Second << n },
		Stall:   time.Minute,
	}
}

// Fetch makes the model directory dir from p. Without offline, a directory
// with its files, it downloads them.
func (f *Fetcher) Fetch(ctx context.Context, e Engine, dir, offline, generator string, p *Package, say func(format string, args ...any)) error {
	st, err := newStaging(dir)
	if err != nil {
		return err
	}
	defer st.remove()
	from := offline
	if offline == "" {
		from = filepath.Join(st.work, "download")
		if err := os.Mkdir(from, 0o700); err != nil {
			return err
		}
		c := f.client()
		for _, r := range p.Files {
			if err := f.download(ctx, c, p.Base+r.Path, filepath.Join(from, r.name()), r, say); err != nil {
				return err
			}
		}
	}
	s := p.Spec(from)
	s.Generator, s.Want = generator, map[string]string{}
	for _, r := range p.Files {
		s.Want[filepath.Join(from, r.name())] = r.SHA256
	}
	if err := build(ctx, e, st, s, say); err != nil {
		return err
	}
	return st.install()
}

func (f *Fetcher) client() *http.Client {
	proxy := httpproxy.FromEnvironment().ProxyFunc()
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 func(r *http.Request) (*url.URL, error) { return proxy(r.URL) },
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
			TLSClientConfig:       f.TLS,
			TLSHandshakeTimeout:   30 * time.Second,
			ResponseHeaderTimeout: f.Stall,
			ForceAttemptHTTP2:     true,
			DisableCompression:    true,
		},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if r.URL.Scheme != "https" {
				return errFinal{fmt.Errorf("refused to be sent on to %s without HTTPS", r.URL.Host)}
			}
			if len(via) >= 5 {
				return errFinal{errors.New("sent on too often")}
			}
			return nil
		},
	}
}

// download gets one file. It goes on where it was if a connection breaks.
func (f *Fetcher) download(ctx context.Context, c *http.Client, from, to string, r Remote, say func(string, ...any)) error {
	u, err := url.Parse(from)
	if err != nil {
		return err
	}
	if u.Scheme != "https" {
		return fmt.Errorf("refused to download %s without HTTPS", r.name())
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // in our staging directory
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	var have int64
	for n := 1; ; n++ {
		have, err = f.try(ctx, c, from, out, have, r)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		host, reason := blame(err, u.Host)
		err = fmt.Errorf("cannot download %s from %s: %w", r.name(), host, reason)
		if _, final := errors.AsType[errFinal](err); final || n == attempts {
			return fmt.Errorf("%w (this computer has to reach huggingface.co and the hosts under hf.co that it sends downloads to, perhaps through HTTPS_PROXY; see also --offline)", err)
		}
		say("%v; trying again", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.Backoff(n)):
		}
	}
	return out.Close() // build checks it again as it reads it
}

// blame finds the host that failed, which may not be the one that was asked,
// and leaves out its URL, which is long and may have a signature in it.
func blame(err error, host string) (string, error) {
	if e, ok := errors.AsType[*url.Error](err); ok {
		if u, perr := url.Parse(e.URL); perr == nil && u.Host != "" {
			host = u.Host
		}
		return host, e.Err
	}
	if e, ok := errors.AsType[*hostError](err); ok {
		return e.host, e.error
	}
	return host, err
}

type hostError struct {
	host string
	error
}

func (e *hostError) Unwrap() error { return e.error }

// try downloads what is missing after have bytes, and returns how much there
// is now.
func (f *Fetcher) try(ctx context.Context, c *http.Client, from string, out *os.File, have int64, r Remote) (int64, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return have, err
	}
	req.Header.Set("User-Agent", "snoopy-camera")
	if have > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
	}
	resp, err := c.Do(req)
	if err != nil {
		return have, err
	}
	defer func() { _ = resp.Body.Close() }()
	fail := func(err error) (int64, error) { return have, &hostError{resp.Request.URL.Host, err} }
	switch {
	case resp.StatusCode == http.StatusOK:
		have = 0
	case resp.StatusCode == http.StatusPartialContent && have > 0 &&
		strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", have)):
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusRequestTimeout:
		return fail(errors.New(resp.Status))
	default:
		return fail(errFinal{errors.New(resp.Status)})
	}
	if n := resp.ContentLength; n >= 0 && have+n != r.Size {
		return fail(errFinal{fmt.Errorf("the file has %d bytes, not %d", have+n, r.Size)})
	}
	if err := out.Truncate(have); err != nil {
		return have, errFinal{err}
	}
	if _, err := out.Seek(have, io.SeekStart); err != nil {
		return have, errFinal{err}
	}
	silent := time.AfterFunc(f.Stall, func() { cancel(errors.New("the connection went silent")) })
	defer silent.Stop()
	buf := make([]byte, 256<<10)
	body := io.LimitReader(resp.Body, r.Size-have+1)
	for {
		n, err := body.Read(buf)
		silent.Reset(f.Stall)
		if have+int64(n) > r.Size {
			return fail(errFinal{fmt.Errorf("the file is larger than %d bytes", r.Size)})
		}
		if _, werr := out.Write(buf[:n]); werr != nil {
			return have, errFinal{werr}
		}
		have += int64(n)
		if f.Progress != nil && n > 0 {
			f.Progress(r.name(), have, r.Size)
		}
		switch {
		case errors.Is(err, io.EOF) && have < r.Size:
			return fail(io.ErrUnexpectedEOF)
		case errors.Is(err, io.EOF):
			return have, nil
		case err != nil:
			return fail(errors.Join(context.Cause(ctx), err))
		}
	}
}
