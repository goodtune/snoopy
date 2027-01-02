// Package remote classifies pictures of the screen with a model behind the
// Anthropic Messages API: Anthropic's own, or that of an inference gateway.
// It sends whole pictures of the screen there, so it is used only if the
// administrator chose it.
//
// It is pure Go, through the official SDK, and works without cgo. It makes one
// attempt for each call and never waits for longer than the timeout; what
// to do when that fails is up to activity.Fallback.
package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"golang.org/x/image/draw"

	"snoopy/internal/camera/activity"
)

// Defaults.
const (
	DefaultURL     = "https://api.anthropic.com"
	DefaultModel   = "claude-haiku-5-5"
	DefaultTimeout = 10 * time.Second
	DefaultWidth   = 1280
	DefaultHeight  = 720
)

const (
	maxTokens   = 256 // the answer needs about 30
	jpegQuality = 85
)

// Config is where to send pictures, and how.
type Config struct {
	URL   string // base URL, without /v1
	Model string
	// One of these: an API key, or a gateway's bearer token. Never log them.
	Key, AuthToken string
	Timeout        time.Duration
	Width, Height  int // the largest picture to send; it keeps its shape
	// Confidence is how sure the model has to say it is. If nil, it is not
	// asked.
	Confidence *float64
}

// HasCredential reports whether there is something to sign in with.
func (c Config) HasCredential() bool { return c.Key != "" || c.AuthToken != "" }

// Host is the host that the pictures go to, for the log.
func (c Config) Host() string {
	u, err := url.Parse(c.URL)
	if err != nil {
		return ""
	}
	return u.Host
}

// Outcome is how a request went.
type Outcome string

// Outcomes. Paused is for a request that was not made, because the last ones
// failed (activity.Fallback).
const (
	OK          Outcome = "ok"
	Failed      Outcome = "error"
	TimedOut    Outcome = "timeout"
	Refused     Outcome = "refused"
	RateLimited Outcome = "rate_limited"
	Invalid     Outcome = "invalid"
	Paused      Outcome = "breaker_open"
)

// Exchange says what a request did, without what it was about.
type Exchange struct {
	Outcome                   Outcome
	Status                    int // of HTTP, or 0
	InputTokens, OutputTokens int64
	Picture                   image.Point // size of the picture that was sent
}

// Options are the classifier's dependencies.
type Options struct {
	Transport http.RoundTripper // nil: the standard one, which honours HTTPS_PROXY
	// Begin, if not nil, is called before each request. It may return
	// another context, and a function to call once the request is over.
	Begin func(context.Context) (context.Context, func(Exchange))
	// Sent, if not nil, is given each picture that the model has answered, as
	// it was sent: a JPEG.
	Sent func(picture []byte)
	// Explain, if not nil, is called with what the model said and what became
	// of it. It is for whoever tries the model by hand: the service must not
	// set it, because it tells what is on the screen.
	Explain func(string)
}

// Error is why there is no answer. Its text is fit for the log: it has
// nothing that the server sent.
type Error struct {
	Outcome Outcome
	reason  string
	// Detail is for the administrator who tries it by hand. It may have
	// what the server said, but never the key.
	Detail string
}

func (e *Error) Error() string { return e.reason }

// Classifier implements activity.Classifier.
type Classifier struct {
	cfg      Config
	begin    func(context.Context) (context.Context, func(Exchange))
	sent     func([]byte)
	explain  func(string)
	messages anthropic.MessageService
	http     *http.Client
	schema   map[string]any
}

// New returns a classifier. It connects to nothing yet.
func New(cfg Config, o Options) *Classifier {
	c := &Classifier{cfg: cfg, begin: o.Begin, sent: o.Sent, explain: o.Explain, schema: schema(cfg.Confidence != nil)}
	if c.begin == nil {
		c.begin = func(ctx context.Context) (context.Context, func(Exchange)) { return ctx, func(Exchange) {} }
	}
	c.http = &http.Client{
		Transport: o.Transport,
		// The picture goes where the administrator said, and nowhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	credential := option.WithAPIKey(cfg.Key)
	if cfg.AuthToken != "" {
		credential = option.WithAuthToken(cfg.AuthToken)
	}
	// Not anthropic.NewClient: that reads the SDK's own environment variables
	// and profiles, and links every other service of the API into the program.
	c.messages = anthropic.NewMessageService(
		option.WithBaseURL(cfg.URL),
		credential,
		option.WithHTTPClient(c.http),
		option.WithMaxRetries(0),
		option.WithoutOpenTelemetry(), // we have our own
	)
	return c
}

// Close implements activity.Classifier.
func (c *Classifier) Close() error {
	c.http.CloseIdleConnections()
	return nil
}

// Classify implements activity.Classifier. An error is an *Error, unless ctx
// is done or the picture is unusable.
func (c *Classifier) Classify(ctx context.Context, f activity.Frame) (activity.Result, error) {
	picture, size, err := encode(f, c.cfg.Width, c.cfg.Height)
	if err != nil {
		return activity.Result{}, err
	}
	start := time.Now()
	rctx, end := c.begin(ctx)
	r, x, err := c.ask(rctx, picture)
	x.Picture = size
	if ctx.Err() != nil {
		x.Outcome, err = Failed, ctx.Err()
	}
	end(x)
	if err != nil {
		return activity.Result{}, err
	}
	if c.sent != nil {
		c.sent(picture)
	}
	r.Source, r.Inference = activity.Remote, max(time.Since(start), 1)
	return r, nil
}

func (c *Classifier) params(picture []byte) anthropic.MessageNewParams {
	text := question
	if c.cfg.Confidence != nil {
		text = questionConfidence
	}
	return anthropic.MessageNewParams{
		Model:     c.cfg.Model,
		MaxTokens: maxTokens,
		// Without cache_control: this is less than 512 tokens, Claude Haiku 5.5
		// caches no less, and every picture is new.
		System: []anthropic.TextBlockParam{{Text: systemPrompt}},
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(
			anthropic.NewImageBlockBase64(string(anthropic.Base64ImageSourceMediaTypeImageJPEG), base64.StdEncoding.EncodeToString(picture)),
			anthropic.NewTextBlock(text),
		)},
		// The cheapest and fastest: a look at the picture is enough.
		Thinking: anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortLow,
			Format: anthropic.JSONOutputFormatParam{Schema: c.schema},
		},
	}
}

func (c *Classifier) ask(ctx context.Context, picture []byte) (activity.Result, Exchange, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	var response *http.Response
	m, err := c.messages.New(ctx, c.params(picture), option.WithResponseInto(&response))
	var x Exchange
	if response != nil {
		x.Status = response.StatusCode
	}
	fail := func(o Outcome, detail, format string, args ...any) (activity.Result, Exchange, error) {
		x.Outcome = o
		return activity.Result{}, x, &Error{Outcome: o, reason: fmt.Sprintf(format, args...), Detail: c.redact(detail)}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fail(TimedOut, "", "no answer within %v", c.cfg.Timeout)
		}
		if api, ok := errors.AsType[*anthropic.Error](err); ok {
			x.Status = api.StatusCode
			if x.Status == http.StatusTooManyRequests {
				return fail(RateLimited, err.Error(), "%s", status(x.Status))
			}
			return fail(Failed, err.Error(), "%s", status(x.Status))
		}
		if x.Status == http.StatusOK {
			return fail(Invalid, err.Error(), "the answer is not a message")
		}
		if x.Status != 0 {
			return fail(Failed, err.Error(), "%s", status(x.Status))
		}
		return fail(Failed, err.Error(), "%v", cause(err))
	}
	if m == nil {
		return fail(Invalid, "", "the answer is empty")
	}
	// Answers that are of no use are paid for as well.
	x.InputTokens = m.Usage.InputTokens + m.Usage.CacheCreationInputTokens + m.Usage.CacheReadInputTokens
	x.OutputTokens = m.Usage.OutputTokens
	switch {
	case x.Status != http.StatusOK:
		return fail(Failed, "", "%s", status(x.Status))
	case m.StopReason == anthropic.StopReasonRefusal:
		return fail(Refused, string(m.StopDetails.Category), "the model refused to answer")
	case m.StopReason != anthropic.StopReasonEndTurn:
		return fail(Invalid, string(m.StopReason), "the model did not finish its answer")
	}
	r, a, ok := parse(m, c.cfg.Confidence)
	if !ok {
		return fail(Invalid, m.RawJSON(), "the answer is not one or two of the activities")
	}
	if c.explain != nil {
		c.explain(fmt.Sprintf("layout=%s terminal_shows_code=%v model=%v -> %s", a.Layout, *a.TerminalShowsCode, a.Activities, r.Names()))
	}
	x.Outcome = OK
	return r, x, nil
}

// answer is what the model writes.
type answer struct {
	Layout            string   `json:"layout"`
	TerminalShowsCode *bool    `json:"terminal_shows_code"`
	Activities        []string `json:"activities"`
	Confidence        *float64 `json:"confidence"`
}

// parse reads the answer from the last text in m. With a floor, the model's
// confidence is in the whole answer: below it, both activities are dropped.
func parse(m *anthropic.Message, floor *float64) (activity.Result, answer, bool) {
	var text string
	for _, b := range m.Content {
		if t, ok := b.AsAny().(anthropic.TextBlock); ok {
			text = t.Text
		}
	}
	var a answer
	if json.Unmarshal([]byte(text), &a) != nil {
		return activity.Result{}, answer{}, false
	}
	r, ok := a.result()
	if !ok {
		return activity.Result{}, answer{}, false
	}
	if floor == nil {
		return r, a, true
	}
	if a.Confidence == nil || *a.Confidence < 0 || *a.Confidence > 1 {
		return activity.Result{}, answer{}, false
	}
	if r.Score = *a.Confidence; r.Score < *floor {
		r.Activity, r.Second = activity.Unknown, ""
	}
	return r, a, true
}

// result checks the answer, and makes the activities agree with what the model
// said it sees:
//
//   - Unless the windows are side by side, only the first activity counts.
//   - A name given twice, as for two terminals, is one activity. Unknown next to
//     another one adds nothing, so that only the other one counts.
//   - A terminal that shows code is software development, unless that is the
//     other activity already.
func (a answer) result() (activity.Result, bool) {
	if a.TerminalShowsCode == nil || len(a.Activities) == 0 || len(a.Activities) > maxAnswers ||
		a.Layout != single && a.Layout != overlapping && a.Layout != sideBySide {
		return activity.Result{}, false
	}
	var found []activity.Activity
	for _, name := range a.Activities {
		i := slices.IndexFunc(labels, func(l label) bool { return l.name == name })
		if i < 0 {
			return activity.Result{}, false
		}
		found = append(found, labels[i].activity)
	}
	if a.Layout != sideBySide {
		found = found[:1]
	}
	r := activity.Result{Activity: found[0]}
	if len(found) == 2 && found[1] != found[0] && found[1] != activity.Unknown {
		if r.Second = found[1]; r.Activity == activity.Unknown {
			r.Activity, r.Second = r.Second, ""
		}
	}
	if *a.TerminalShowsCode && r.Activity != activity.SoftwareDevelopment && r.Second != activity.SoftwareDevelopment {
		switch activity.Terminal {
		case r.Activity:
			r.Activity = activity.SoftwareDevelopment
		case r.Second:
			r.Second = activity.SoftwareDevelopment
		}
	}
	return r, true
}

func status(code int) string {
	s := strings.TrimSpace(fmt.Sprintf("HTTP status %d %s", code, http.StatusText(code)))
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		s += ": check the key"
	case http.StatusNotFound:
		s += ": check the address and the model"
	case http.StatusBadRequest:
		s += ": check that the model supports the request"
	}
	return s
}

// cause leaves out what the log need not repeat: the URL.
func cause(err error) error {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	if d, ok := errors.AsType[*net.DNSError](err); ok {
		return fmt.Errorf("cannot find the host: %s", d.Err)
	}
	return err
}

func (c *Classifier) redact(s string) string {
	for _, secret := range []string{c.cfg.Key, c.cfg.AuthToken} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[key]")
		}
	}
	return s
}

// encode returns the whole screen as a JPEG that fits into w x h. It is
// never enlarged.
func encode(f activity.Frame, w, h int) ([]byte, image.Point, error) {
	if f.Image == nil || f.Rect.Empty() || !f.Rect.In(f.Image.Rect) {
		return nil, image.Point{}, errors.New("unusable picture")
	}
	src := f.Image.SubImage(f.Rect)
	size := fit(f.Rect.Size(), w, h)
	if size != f.Rect.Size() {
		dst := image.NewRGBA(image.Rectangle{Max: size})
		// Despite its name, it averages all pixels when it shrinks.
		draw.BiLinear.Scale(dst, dst.Rect, src, src.Bounds(), draw.Src, nil)
		src = dst
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, src, &jpeg.Options{Quality: jpegQuality}); err != nil {
		return nil, image.Point{}, err
	}
	return b.Bytes(), size, nil
}

func fit(s image.Point, w, h int) image.Point {
	switch {
	case s.X <= w && s.Y <= h:
		return s
	case s.X*h > s.Y*w:
		return image.Pt(w, max((s.Y*w+s.X/2)/s.X, 1))
	}
	return image.Pt(max((s.X*h+s.Y/2)/s.Y, 1), h)
}
