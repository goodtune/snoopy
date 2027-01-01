package modeldir

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/activitytest"
)

// offline makes every attempt to use the network fail the test.
func offline(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { _ = l.Close(); <-done }) // it reports to the test
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			t.Error("something used the network")
			_ = c.Close()
		}
	}()
	setProxy(t, "http://"+l.Addr().String(), "")
	old := http.DefaultTransport
	http.DefaultTransport = dialled{t}
	t.Cleanup(func() { http.DefaultTransport = old })
}

// setProxy sets both spellings of the variables, whatever the computer that
// runs the tests has set.
func setProxy(t *testing.T, proxy, except string) {
	for _, n := range []string{"HTTPS_PROXY", "https_proxy"} {
		t.Setenv(n, proxy)
	}
	for _, n := range []string{"NO_PROXY", "no_proxy"} {
		t.Setenv(n, except)
	}
}

type dialled struct{ t *testing.T }

func (d dialled) RoundTrip(r *http.Request) (*http.Response, error) {
	d.t.Errorf("request to %s", r.URL)
	return nil, errors.New("no network")
}

func write(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// others are names that no common export has.
var others = activitytest.Names{Pixels: "picture", Image: "picture_vector", Tokens: "words", Text: "words_vector"}

// pair is a model in separate files, with its own ideas about everything.
func pair(t *testing.T) Spec {
	dir := t.TempDir()
	return Spec{
		Name: "pair", Source: activity.Imported, LogitScale: 30,
		Vision:       write(t, dir, "see.onnx", activitytest.Model(activitytest.Vision(others, 48))),
		Text:         write(t, dir, "read.onnx", activitytest.Model(activitytest.Text(others, 64))),
		Tokenizer:    write(t, dir, "tokenizer.json", activitytest.Tokenizer(true)),
		Preprocessor: write(t, dir, "pre.json", []byte(`{"do_resize": true, "size": {"height": 48, "width": 48}, "do_center_crop": false, "resample": 2, "rescale_factor": 0.00392156862745098, "do_normalize": true, "image_mean": [0.5, 0.5, 0.5], "image_std": [0.5, 0.25, 0.5]}`)),
	}
}

type lines []string

func (l *lines) say(f string, a ...any)    { *l = append(*l, fmt.Sprintf(f, a...)) }
func (l *lines) has(s string) bool         { return strings.Contains(strings.Join(*l, "\n"), s) }
func list(t *testing.T, d string) []string { return slices.Sorted(maps.Keys(tree(t, d))) }

func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = ""
		if !d.IsDir() {
			b, err := os.ReadFile(p) //nolint:gosec // in a test directory
			out[rel] = string(b)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestImport(t *testing.T) {
	offline(t)
	s := pair(t)
	root := t.TempDir()
	dir := filepath.Join(root, "deep", "model")
	var said lines
	if err := Import(t.Context(), new(activitytest.Engine), dir, s, said.say); err != nil {
		t.Fatal(err)
	}
	if got := list(t, root); !slices.Equal(got, []string{"deep", "deep/model", "deep/model/image_encoder.onnx", "deep/model/model.json"}) {
		t.Errorf("files: %v", got)
	}
	m, err := Check(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "pair" || m.Source != activity.Imported || m.Input != "picture" || m.Output != "picture_vector" || m.Size != 48 ||
		m.Crop != activity.Squash || m.Interpolation != activity.Bilinear || m.Std != [3]float32{0.5, 0.25, 0.5} ||
		m.LogitScale != 30 || m.Dimension != 3 || m.Text != (activity.TextInput{Context: 64, LowerCase: true}) || m.Threshold != nil || len(m.Files) != 4 {
		t.Errorf("manifest: %+v", m)
	}
	// The image encoder is exactly the file that was given.
	if sum, _ := activity.FileSHA256(s.Vision); m.SHA256 != sum || m.Files[0].SHA256 != sum || m.Files[0].Name != "see.onnx" {
		t.Errorf("image encoder: %s, files %+v", m.SHA256, m.Files)
	}
	// This text encoder adds up the padding as well.
	if !said.has("--pad-id") {
		t.Errorf("said %q", said)
	}
	for _, p := range []string{filepath.Join(root, "deep"), dir} {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, %v", p, st.Mode(), err)
		}
	}
}

func TestImportOneFileWithFlags(t *testing.T) {
	n := activitytest.Usual
	s := Spec{Name: "both", Source: activity.Imported, LogitScale: 100, Size: 32, Interpolation: activity.Bicubic, Mean: &[3]float32{}, Std: &[3]float32{1, 1, 1}}
	dir := t.TempDir()
	s.Vision = write(t, dir, "both.onnx", activitytest.Model(activitytest.Vision(n, 0), activitytest.Text(n, 0)))
	s.Text, s.Tokenizer = s.Vision, write(t, dir, "tokenizer.json", activitytest.Tokenizer(false))
	e := &activitytest.Engine{OnEmbed: func(p string) {
		if b, err := os.ReadFile(p); err != nil || string(b) != string(activitytest.Model(activitytest.Text(n, 0))) { //nolint:gosec // in a test directory
			t.Errorf("the text encoder was not cut out: %v", err)
		}
	}}
	var said lines
	out := filepath.Join(t.TempDir(), "model")
	if err := Import(t.Context(), e, out, s, said.say); err != nil {
		t.Fatal(err)
	}
	m, err := Check(out)
	if err != nil || m.Size != 32 || m.Crop != activity.Center || m.Text.Context != 77 || len(m.Files) != 2 {
		t.Errorf("%+v, %v", m, err)
	}
	// With a mask, the padding does not matter, and nothing is said about it.
	if said.has("--pad-id") {
		t.Errorf("said %q", said)
	}
	if b := tree(t, out)["image_encoder.onnx"]; b != string(activitytest.Model(activitytest.Vision(n, 0))) {
		t.Error("the image encoder was not cut out")
	}
}

func TestImportRefuses(t *testing.T) {
	dir := t.TempDir()
	n := others
	ambiguous := activitytest.Model(activitytest.Vision(n, 48), activitytest.Output("v/flat", 1, 1, 3))
	half := activitytest.Model(activitytest.Input("picture", 10, 1, 3, 48, 48), activitytest.Output("picture_vector", 10, 1, 3))
	external := activitytest.Model(activitytest.Vision(n, 48), activitytest.Field(5, slices.Concat(activitytest.Field(8, "w"), activitytest.Field(14, 1))))
	for name, c := range map[string]struct {
		change func(*Spec)
		want   string
	}{
		"no such file":     {func(s *Spec) { s.Vision += "x" }, "no such file"},
		"a directory":      {func(s *Spec) { s.Vision = dir }, "not a file"},
		"not a model":      {func(s *Spec) { s.Vision = s.Tokenizer }, "not an ONNX model"},
		"ambiguous":        {func(s *Spec) { s.Vision = write(t, dir, "a", ambiguous) }, "--vision-output"},
		"no such output":   {func(s *Spec) { s.TextOutput = "sentence" }, "only: words_vector"},
		"16-bit":           {func(s *Spec) { s.Vision = write(t, dir, "h", half) }, "FP32"},
		"external weights": {func(s *Spec) { s.Vision = write(t, dir, "e", external) }, "another file"},
		"text as vision":   {func(s *Spec) { s.Vision = s.Text }, "--vision-input"},
		"another size":     {func(s *Spec) { s.Size = 224 }, "48 pixels"},
		"another context":  {func(s *Spec) { s.Context = 77 }, "64 tokens"},
		"nothing known":    {func(s *Spec) { s.Preprocessor = "" }, "--preprocessor"},
		"tokenizer":        {func(s *Spec) { s.Tokenizer = write(t, dir, "t", []byte(`{"model":{"type":"Unigram"}}`)) }, "Unigram"},
		"one meaning":      {func(s *Spec) { s.Mean = nil; s.Pad = -1 }, "text encoder"},
	} {
		s := pair(t)
		c.change(&s)
		out := filepath.Join(t.TempDir(), "model")
		err := Import(t.Context(), new(activitytest.Engine), out, s, func(string, ...any) {})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
		if got := list(t, filepath.Dir(out)); len(got) != 0 {
			t.Errorf("%s: left %v", name, got)
		}
	}
}

func TestPreprocessorConfig(t *testing.T) {
	for name, c := range map[string]struct {
		in   string
		want activity.Model
	}{
		"usual":       {`{"size": {"shortest_edge": 224}, "crop_size": {"height": 224, "width": 224}, "do_center_crop": true, "resample": 3, "image_mean": [0.1, 0.2, 0.3], "image_std": [1, 2, 3]}`, activity.Model{Size: 224, Crop: activity.Center, Interpolation: activity.Bicubic, Mean: [3]float32{0.1, 0.2, 0.3}, Std: [3]float32{1, 2, 3}}},
		"number":      {`{"size": 256, "crop_size": 256, "resample": 2, "do_normalize": false}`, activity.Model{Size: 256, Crop: activity.Center, Interpolation: activity.Bilinear, Std: [3]float32{1, 1, 1}}},
		"square":      {`{"size": {"height": 256, "width": 256}, "resample": 2, "do_normalize": false}`, activity.Model{Size: 256, Crop: activity.Squash, Interpolation: activity.Bilinear, Std: [3]float32{1, 1, 1}}},
		"nothing":     {`{}`, activity.Model{}},
		"nearest":     {`{"size": 256, "resample": 0, "do_normalize": false}`, activity.Model{}},
		"no mean":     {`{"size": 256, "resample": 2}`, activity.Model{}},
		"oblong":      {`{"size": {"height": 256, "width": 128}, "resample": 2, "do_normalize": false}`, activity.Model{}},
		"margin":      {`{"size": 256, "crop_size": 224, "resample": 2, "do_normalize": false}`, activity.Model{}},
		"uncropped":   {`{"size": 256, "do_center_crop": false, "resample": 2, "do_normalize": false}`, activity.Model{}},
		"not resized": {`{"size": 256, "do_resize": false, "resample": 2, "do_normalize": false}`, activity.Model{}},
		"other scale": {`{"size": 256, "rescale_factor": 0.0078, "resample": 2, "do_normalize": false}`, activity.Model{}},
	} {
		var m activity.Model
		err := preprocessorConfig([]byte(c.in), &m)
		if c.want.Size == 0 {
			if err == nil {
				t.Errorf("%s: accepted", name)
			}
			continue
		}
		if err != nil || m.Size != c.want.Size || m.Crop != c.want.Crop || m.Interpolation != c.want.Interpolation || m.Mean != c.want.Mean || m.Std != c.want.Std {
			t.Errorf("%s: %+v, %v", name, m, err)
		}
	}
}

// upstream stands in for the host of the supported model.
type upstream struct {
	*httptest.Server
	files    map[string][]byte
	requests atomic.Int32
	// before may answer a request in another way; n counts from 1.
	before func(w http.ResponseWriter, r *http.Request, n int32) bool
}

func newUpstream(t *testing.T) *upstream {
	n := activitytest.Usual
	u := &upstream{files: map[string][]byte{
		"onnx/model.onnx": activitytest.Model(activitytest.Vision(n, 32), activitytest.Text(n, 77)),
		"tokenizer.json":  activitytest.Tokenizer(false),
	}}
	u.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u.before != nil && u.before(w, r, u.requests.Add(1)) {
			return
		}
		b, ok := u.files[strings.TrimPrefix(r.URL.Path, "/pinned/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(string(b)))
	}))
	u.Config.ErrorLog = nil
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) pkg() *Package {
	p := &Package{Title: "test", Base: u.URL + "/pinned/", Spec: func(dir string) Spec {
		model := filepath.Join(dir, "model.onnx")
		return Spec{
			Name: "small", License: "MIT", LicenseText: []byte("do as you like\n"), Source: activity.Fetched, Repository: "https://example.com/small", Revision: "1",
			Vision: model, Text: model, Tokenizer: filepath.Join(dir, "tokenizer.json"),
			Size: 32, Interpolation: activity.Bicubic, Mean: &[3]float32{}, Std: &[3]float32{1, 1, 1}, LogitScale: 50,
		}
	}}
	for _, name := range []string{"onnx/model.onnx", "tokenizer.json"} {
		sum := sha256.Sum256(u.files[name])
		p.Files = append(p.Files, Remote{name, int64(len(u.files[name])), hex.EncodeToString(sum[:])})
	}
	return p
}

func (u *upstream) fetcher() *Fetcher {
	pool := x509.NewCertPool()
	pool.AddCert(u.Certificate())
	return &Fetcher{TLS: &tls.Config{RootCAs: pool}, Backoff: func(int) time.Duration { return 0 }, Stall: 5 * time.Second}
}

func TestFetch(t *testing.T) {
	u := newUpstream(t)
	dir := filepath.Join(t.TempDir(), "model")
	f := u.fetcher()
	seen := map[string]int64{}
	f.Progress = func(name string, done, _ int64) { seen[name] = done }
	if err := f.Fetch(t.Context(), new(activitytest.Engine), dir, "", "test 1", u.pkg(), t.Logf); err != nil {
		t.Fatal(err)
	}
	m, err := Check(dir)
	if err != nil || m.Source != activity.Fetched || m.Revision != "1" || m.Generator != "test 1" || m.Created.IsZero() || len(m.Files) != 2 {
		t.Errorf("%+v, %v", m, err)
	}
	if got := list(t, filepath.Dir(dir)); !slices.Equal(got, []string{"model", "model/LICENSE", "model/image_encoder.onnx", "model/model.json"}) {
		t.Errorf("files: %v", got)
	}
	if seen["model.onnx"] != int64(len(u.files["onnx/model.onnx"])) {
		t.Errorf("progress: %v", seen)
	}
}

func TestFetchOffline(t *testing.T) {
	u := newUpstream(t)
	p := u.pkg()
	offline(t)
	files, dir := t.TempDir(), filepath.Join(t.TempDir(), "model")
	write(t, files, "model.onnx", u.files["onnx/model.onnx"])
	fetch := func() error {
		return NewFetcher().Fetch(t.Context(), new(activitytest.Engine), dir, files, "", p, t.Logf)
	}
	if err := fetch(); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without the tokenizer: %v", err)
	}
	write(t, files, "tokenizer.json", u.files["tokenizer.json"])
	if err := fetch(); err != nil {
		t.Fatal(err)
	}
	// The same check applies to files from elsewhere.
	write(t, files, "model.onnx", append(slices.Clone(u.files["onnx/model.onnx"]), 0))
	if _, ok := errors.AsType[*ChecksumError](fetch()); !ok {
		t.Error("another file was accepted")
	}
}

// Whatever goes wrong, what was installed stays, and nothing else is left.
func TestFailuresChangeNothing(t *testing.T) {
	good := newUpstream(t)
	dir := filepath.Join(t.TempDir(), "model")
	if err := good.fetcher().Fetch(t.Context(), new(activitytest.Engine), dir, "", "", good.pkg(), t.Logf); err != nil {
		t.Fatal(err)
	}
	before := tree(t, filepath.Dir(dir))
	fail := errors.New("no good")
	for name, c := range map[string]struct {
		upstream func(*upstream)
		pkg      func(*Package)
		engine   activitytest.Engine
		want     string
		requests int32 // at most; 0: any
	}{
		"changed":      {upstream: func(u *upstream) { b := u.files["onnx/model.onnx"]; b[len(b)-1] ^= 1 }, want: "SHA-256"},
		"shorter":      {upstream: func(u *upstream) { b := u.files["tokenizer.json"]; u.files["tokenizer.json"] = b[:len(b)-1] }, want: "bytes, not"},
		"longer":       {upstream: func(u *upstream) { u.files["tokenizer.json"] = append(u.files["tokenizer.json"], ' ') }, want: "bytes, not"},
		"gone":         {upstream: func(u *upstream) { delete(u.files, "onnx/model.onnx") }, want: "404", requests: 1},
		"does not run": {engine: activitytest.Engine{Fail: fail}, want: "no good"},
		"endless": {upstream: func(u *upstream) {
			u.before = func(w http.ResponseWriter, _ *http.Request, _ int32) bool {
				w.Header().Set("Transfer-Encoding", "chunked")
				for range 1 << 10 {
					if _, err := w.Write(make([]byte, 64<<10)); err != nil {
						break
					}
				}
				return true
			}
		}, want: "larger than", requests: 1},
		"never complete": {upstream: func(u *upstream) {
			u.before = func(w http.ResponseWriter, _ *http.Request, _ int32) bool {
				w.Header().Set("Content-Length", fmt.Sprint(len(u.files["onnx/model.onnx"])))
				return true
			}
		}, want: "cannot download model.onnx from 127.0.0.1"},
		"downgrade": {upstream: func(u *upstream) {
			u.before = func(w http.ResponseWriter, r *http.Request, _ int32) bool {
				http.Redirect(w, r, "http://127.0.0.1:1/model.onnx?signature=secret", http.StatusFound)
				return true
			}
		}, want: "without HTTPS", requests: 1},
		"not HTTPS": {pkg: func(p *Package) { p.Base = strings.Replace(p.Base, "https", "http", 1) }, want: "without HTTPS"},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpstream(t)
			p := u.pkg()
			if c.upstream != nil {
				c.upstream(u)
			}
			if c.pkg != nil {
				c.pkg(p)
			}
			err := u.fetcher().Fetch(t.Context(), &c.engine, dir, "", "", p, t.Logf)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret") {
				t.Errorf("%v, want %q", err, c.want)
			}
			if n := u.requests.Load(); c.requests > 0 && u.before != nil && n > c.requests {
				t.Errorf("%d requests", n)
			}
			if after := tree(t, filepath.Dir(dir)); !maps.Equal(after, before) {
				t.Errorf("now there are %v", slices.Sorted(maps.Keys(after)))
			}
		})
	}
}

func TestDownloadGoesOn(t *testing.T) {
	u := newUpstream(t)
	model := u.files["onnx/model.onnx"]
	var ranges []string
	u.before = func(w http.ResponseWriter, r *http.Request, n int32) bool {
		if !strings.HasSuffix(r.URL.Path, "model.onnx") {
			return false
		}
		ranges = append(ranges, r.Header.Get("Range"))
		switch n {
		case 1:
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return true
		case 2: // breaks off
			w.Header().Set("Content-Length", fmt.Sprint(len(model)))
			_, _ = w.Write(model[:1000])
			return true
		}
		return false
	}
	dir := filepath.Join(t.TempDir(), "model")
	if err := u.fetcher().Fetch(t.Context(), new(activitytest.Engine), dir, "", "", u.pkg(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ranges, []string{"", "", "bytes=1000-"}) {
		t.Errorf("ranges: %q", ranges)
	}
}

func TestSilentConnection(t *testing.T) {
	u := newUpstream(t)
	u.before = func(w http.ResponseWriter, r *http.Request, _ int32) bool {
		w.Header().Set("Content-Length", fmt.Sprint(len(u.files["onnx/model.onnx"])))
		_, _ = w.Write([]byte("x"))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		return true
	}
	f := u.fetcher()
	f.Stall = 20 * time.Millisecond
	err := f.Fetch(t.Context(), new(activitytest.Engine), filepath.Join(t.TempDir(), "model"), "", "", u.pkg(), t.Logf)
	if err == nil || !strings.Contains(err.Error(), "silent") {
		t.Error(err)
	}
}

func TestInterrupted(t *testing.T) {
	u := newUpstream(t)
	ctx, cancel := context.WithCancel(t.Context())
	u.before = func(_ http.ResponseWriter, r *http.Request, _ int32) bool {
		cancel()
		<-r.Context().Done()
		return true
	}
	root := t.TempDir()
	err := u.fetcher().Fetch(ctx, new(activitytest.Engine), filepath.Join(root, "model"), "", "", u.pkg(), t.Logf)
	if !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if got := list(t, root); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}

// HTTPS_PROXY is honoured, and so is NO_PROXY.
func TestProxy(t *testing.T) {
	u := newUpstream(t)
	var tunnels atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "example.com:443" {
			t.Errorf("proxy: %s %s", r.Method, r.Host)
			return
		}
		tunnels.Add(1)
		up, err := net.Dial("tcp", u.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		down, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(down, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
		go func() { _, _ = io.Copy(down, up); _ = down.Close() }()
	}))
	defer proxy.Close()
	setProxy(t, proxy.URL, "")
	p := u.pkg()
	p.Base = "https://example.com/pinned/" // the name in httptest's certificate
	if err := u.fetcher().Fetch(t.Context(), new(activitytest.Engine), filepath.Join(t.TempDir(), "model"), "", "", p, t.Logf); err != nil || tunnels.Load() == 0 {
		t.Errorf("%v, %d tunnels", err, tunnels.Load())
	}
	setProxy(t, proxy.URL, "blocked.invalid")
	p.Base = "https://blocked.invalid/pinned/"
	err := u.fetcher().Fetch(t.Context(), new(activitytest.Engine), filepath.Join(t.TempDir(), "model"), "", "", p, t.Logf)
	if err == nil || !strings.Contains(err.Error(), "from blocked.invalid") {
		t.Errorf("without the proxy: %v", err)
	}
}

func TestOnlyModelDirectoriesAreReplaced(t *testing.T) {
	root := t.TempDir()
	write(t, root, "precious", nil)
	for _, dir := range []string{root, filepath.Join(root, "precious"), "/", "relative"} {
		if s, err := newStaging(dir); err == nil {
			s.remove()
			t.Errorf("%s would be replaced", dir)
		}
	}
}

// Without RENAME_EXCHANGE, the old directory comes back if the new one
// cannot be put in its place.
func TestReplaceWithoutSwapping(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "model")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, dir, activity.ManifestName, []byte("old"))
	s, err := newStaging(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.remove()
	model := s.model
	s.model = filepath.Join(s.root, "gone")
	if err := s.replace(); err == nil || tree(t, dir)[activity.ManifestName] != "old" {
		t.Errorf("%v, %v", err, tree(t, dir))
	}
	s.model = model
	write(t, s.model, activity.ManifestName, []byte("new"))
	if err := s.replace(); err != nil || tree(t, dir)[activity.ManifestName] != "new" {
		t.Errorf("%v, %v", err, tree(t, dir))
	}
}

func TestLeftoversAreRemoved(t *testing.T) {
	root := t.TempDir()
	for name, age := range map[string]time.Duration{".model.new-1": 48 * time.Hour, ".model.new-2": time.Hour} {
		p := filepath.Join(root, name)
		if err := errors.Join(os.Mkdir(p, 0o700), os.Chtimes(p, time.Time{}, time.Now().Add(-age))); err != nil {
			t.Fatal(err)
		}
	}
	s, err := newStaging(filepath.Join(root, "model"))
	if err != nil {
		t.Fatal(err)
	}
	s.remove()
	if got := list(t, root); !slices.Equal(got, []string{".model.new-2"}) {
		t.Errorf("left %v", got)
	}
}

func TestCheck(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "model")
	if err := Import(t.Context(), new(activitytest.Engine), dir, pair(t), t.Logf); err != nil {
		t.Fatal(err)
	}
	encoder := filepath.Join(dir, encoderName)
	for name, mode := range map[string]os.FileMode{"secret": 0o600, "writable": 0o666} {
		if err := os.Chmod(encoder, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Check(dir); err == nil || !strings.Contains(err.Error(), encoderName) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := errors.Join(os.WriteFile(encoder, []byte("x"), 0o600), os.Chmod(encoder, 0o644)); err != nil { //nolint:gosec // as installed
		t.Fatal(err)
	}
	if _, err := Check(dir); err == nil {
		t.Error("a changed image encoder passed")
	}
}

func TestTinyCLIPIsPinned(t *testing.T) {
	p := TinyCLIP()
	if !strings.HasPrefix(p.Base, "https://") || !strings.Contains(p.Base, "/"+tinyCLIPRevision+"/") || len(tinyCLIPRevision) != 40 {
		t.Error(p.Base)
	}
	for _, f := range p.Files {
		if b, err := hex.DecodeString(f.SHA256); err != nil || len(b) != 32 || f.Size <= 0 {
			t.Errorf("%+v", f)
		}
	}
	if s := p.Spec("/x"); !strings.Contains(string(s.LicenseText), "Microsoft Corporation") || s.Vision != "/x/model.onnx" {
		t.Errorf("%+v", s)
	}
}
