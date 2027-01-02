// Package remotetest is a server for tests that speaks enough of the
// Anthropic Messages API to answer package remote.
package remotetest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Key is the credential that the server accepts, as a bearer token.
const Key = "test-key-5f2c"

// Request is what the server got.
type Request struct {
	Path   string
	Header http.Header
	Body   map[string]any
	Raw    []byte // the body as it was sent
}

// Server answers with Reply until it is changed with Set.
type Server struct {
	URL string

	t        testing.TB
	mu       sync.Mutex
	reply    http.HandlerFunc
	requests []Request
}

// New starts a server that answers with reply.
func New(t testing.TB, reply http.HandlerFunc) *Server {
	s := &Server{t: t, reply: reply}
	h := httptest.NewServer(s)
	t.Cleanup(h.Close)
	s.URL = h.URL
	return s
}

// Set changes the answer.
func (s *Server) Set(reply http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply = reply
}

// Requests returns the requests so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	got := Request{Path: r.Method + " " + r.URL.Path, Header: r.Header, Raw: b}
	if err != nil || json.Unmarshal(b, &got.Body) != nil {
		s.t.Errorf("unreadable request: %v", err)
	}
	s.mu.Lock()
	s.requests = append(s.requests, got)
	reply := s.reply
	s.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+Key {
		// As a careless gateway would: the log must not repeat this.
		reply = Status(http.StatusUnauthorized, "invalid key "+r.Header.Get("Authorization"))
	}
	reply(w, r)
}

func write(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// Message answers with text, 1500 input and 12 output tokens.
func Message(text, stopReason string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		content := []any{}
		if text != "" {
			content = append(content, map[string]any{"type": "text", "text": text})
		}
		write(w, http.StatusOK, map[string]any{
			"id": "msg_test", "type": "message", "role": "assistant", "model": "test", "content": content,
			"stop_reason": stopReason, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 1500, "output_tokens": 12},
		})
	}
}

// Activity answers with activities, by the model's names for them (see
// remote/prompt.go). Two are for windows side by side.
func Activity(names ...string) http.HandlerFunc {
	layout := "single"
	if len(names) > 1 {
		layout = "side_by_side"
	}
	return Answer(layout, false, names...)
}

// Answer answers with everything that the model is asked.
func Answer(layout string, terminalShowsCode bool, names ...string) http.HandlerFunc {
	b, _ := json.Marshal(map[string]any{"layout": layout, "terminal_shows_code": terminalShowsCode, "activities": names})
	return Message(string(b), "end_turn")
}

// Status answers with an error.
func Status(code int, text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		write(w, code, map[string]any{"type": "error", "error": map[string]any{"type": "some_error", "message": text}})
	}
}
