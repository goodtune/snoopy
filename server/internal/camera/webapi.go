package camera

import (
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// webEvery is how often a new picture is offered to snoopy-hub.
const webEvery = 2 * time.Second

// webAPI serves the camera's picture the way the recorder serves the
// screen, which is what snoopy-hub reads: /sse/image announces each new
// picture and /images/ serves it. The caller checks who is asking.
type webAPI struct {
	jpeg func() ([]byte, error)
	now  func() time.Time

	mu    sync.Mutex
	name  int64 // of the newest picture: when it was taken, in ms
	taken map[int64][]byte
}

func newWebAPI(jpeg func() ([]byte, error)) *webAPI {
	return &webAPI{jpeg: jpeg, now: time.Now, taken: map[int64][]byte{}}
}

// newest returns the name of a picture that is at most webEvery old. It is
// made only while someone is watching, and once for all who are.
func (a *webAPI) newest() (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now().UnixMilli()
	if age := now - a.name; age >= 0 && age < webEvery.Milliseconds()*9/10 {
		return a.name, nil
	}
	b, err := a.jpeg()
	if err != nil {
		return 0, err
	}
	a.name, a.taken[now] = now, b
	for n := range a.taken {
		if d := now - n; d < 0 || d > 5*webEvery.Milliseconds() {
			delete(a.taken, n)
		}
	}
	return now, nil
}

func (a *webAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	case r.URL.Path == "/sse/image":
		a.events(w, r)
	case strings.HasPrefix(r.URL.Path, "/images/"):
		a.image(w, path.Base(r.URL.Path))
	default:
		http.NotFound(w, r)
	}
}

func (a *webAPI) image(w http.ResponseWriter, file string) {
	n, err := strconv.ParseInt(strings.TrimSuffix(file, ".jpg"), 10, 64)
	if file == "waiting.jpg" { // the recorder's first picture; the hub checks health by it
		n, err = a.newest()
	}
	a.mu.Lock()
	b := a.taken[n]
	a.mu.Unlock()
	if err != nil || b == nil {
		http.Error(w, "no such picture", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

func (a *webAPI) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	t := time.NewTicker(webEvery)
	defer t.Stop()
	for {
		n, err := a.newest()
		if err != nil {
			return
		}
		_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, err := fmt.Fprintf(w, "data: /images/%d.jpg\n\n", n); err != nil {
			return
		}
		if rc.Flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
		}
	}
}
