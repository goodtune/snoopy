package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"snoopy/internal/camera/activity"
	"snoopy/internal/camera/activity/remote/remotetest"
)

// screen is a picture of w x h with black bars around it, as the camera has
// it. Its left half is red, its right half blue.
func screen(w, h int) activity.Frame {
	m := image.NewYCbCr(image.Rect(0, 0, w+40, h+20), image.YCbCrSubsampleRatio420)
	r := image.Rect(20, 10, 20+w, 10+h)
	for y := range m.Rect.Dy() {
		for x := range m.Rect.Dx() {
			c := color.YCbCr{Y: 0, Cb: 128, Cr: 128}
			if p := image.Pt(x, y); p.In(r) {
				c.Y, c.Cb, c.Cr = color.RGBToYCbCr(200, 0, 0)
				if x >= 20+w/2 {
					c.Y, c.Cb, c.Cr = color.RGBToYCbCr(0, 0, 200)
				}
			}
			m.Y[m.YOffset(x, y)], m.Cb[m.COffset(x, y)], m.Cr[m.COffset(x, y)] = c.Y, c.Cb, c.Cr
		}
	}
	return activity.Frame{Image: m, Rect: r, ID: 1}
}

func config(url string) Config {
	return Config{URL: url, Model: DefaultModel, Key: remotetest.Key, Timeout: 5 * time.Second, Width: DefaultWidth, Height: DefaultHeight}
}

// ask returns the answer and what Begin's function was told.
func ask(t *testing.T, c Config) (activity.Result, Exchange, error) {
	t.Helper()
	var x Exchange
	n := 0
	cl := New(c, Options{Begin: func(ctx context.Context) (context.Context, func(Exchange)) {
		return ctx, func(now Exchange) { x = now; n++ }
	}})
	defer func() { _ = cl.Close() }()
	r, err := cl.Classify(t.Context(), screen(640, 360))
	if n != 1 {
		t.Errorf("%d exchanges reported", n)
	}
	return r, x, err
}

func TestRequest(t *testing.T) {
	// The environment of whoever starts the camera must not matter.
	t.Setenv("ANTHROPIC_API_KEY", "wrong")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "wrong")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Wrong: yes")
	s := remotetest.New(t, remotetest.Activity("gaming"))
	c := config(s.URL + "/anthropic")
	for range 2 {
		if r, _, err := ask(t, c); err != nil || r.Activity != activity.Gaming || r.Source != activity.Remote || r.Inference <= 0 {
			t.Fatalf("%+v, %v", r, err)
		}
	}
	all := s.Requests()
	if len(all) != 2 || !reflect.DeepEqual(all[0].Body, all[1].Body) {
		t.Fatalf("%d requests, or not the same", len(all))
	}
	got := all[0]
	if got.Path != "POST /anthropic/v1/messages" || got.Header.Get("X-Wrong") != "" || got.Header.Get("Anthropic-Version") == "" {
		t.Errorf("%s %v", got.Path, got.Header)
	}
	var keys []string
	for k := range got.Body {
		keys = append(keys, k)
	}
	if len(keys) != 6 { // no sampling parameters, tools, stream or metadata
		t.Errorf("parameters: %v", keys)
	}
	blocks := got.Body["messages"].([]any)[0].(map[string]any)["content"].([]any)
	source := blocks[0].(map[string]any)["source"].(map[string]any)
	data, err := base64.StdEncoding.DecodeString(source["data"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if size, err := jpeg.DecodeConfig(bytes.NewReader(data)); err != nil || size.Width != 640 || size.Height != 360 {
		t.Errorf("picture: %+v, %v", size, err)
	}
	source["data"] = "..."
	want := map[string]any{}
	if err := json.Unmarshal([]byte(`{
		"model": "claude-haiku-5-5", "max_tokens": 256,
		"thinking": {"type": "disabled"},
		"output_config": {"effort": "low", "format": {"type": "json_schema", "schema": {
			"type": "object", "additionalProperties": false, "required": ["layout", "terminal_shows_code", "activities"],
			"properties": {
				"layout": {"type": "string", "enum": ["single", "overlapping", "side_by_side"]},
				"terminal_shows_code": {"type": "boolean"},
				"activities": {"type": "array", "minItems": 1, "items": {"type": "string", "enum": ["coding", "shell_commands", "gaming",
					"web_browsing", "office_productivity", "video_playback", "messaging", "desktop", "unknown"]}}}}}},
		"messages": [{"role": "user", "content": [
			{"type": "image", "source": {"type": "base64", "media_type": "image/jpeg", "data": "..."}},
			{"type": "text", "text": "What is this screen being used for?"}]}]
	}`), &want); err != nil {
		t.Fatal(err)
	}
	system := got.Body["system"].([]any)
	delete(got.Body, "system")
	if !reflect.DeepEqual(got.Body, want) {
		t.Errorf("request:\n%v\nwant:\n%v", got.Body, want)
	}
	text := system[0].(map[string]any)["text"].(string)
	for _, l := range labels {
		if l.meaning == "" || strings.Count(text, "- "+l.name+": ") != 1 {
			t.Errorf("the system prompt does not describe %s", l.name)
		}
	}
	if len(system) != 1 {
		t.Errorf("system prompt: %v", system)
	}
	// The model writes the properties in the order of the schema. What it sees
	// has to come before what it makes of that.
	last := -1
	for _, name := range []string{"layout", "terminal_shows_code", "activities"} {
		at := bytes.Index(got.Raw, []byte(`"`+name+`":{`))
		if at <= last {
			t.Errorf("%s is not in its place in the schema", name)
		}
		last = at
	}
}

// Every activity has one name for the model.
func TestLabels(t *testing.T) {
	names, activities := map[string]bool{}, map[activity.Activity]bool{}
	for _, l := range labels {
		names[l.name], activities[l.activity] = true, true
	}
	for _, a := range append(activity.Activities[:], activity.Unknown) {
		if !activities[a] {
			t.Errorf("the model cannot answer %s", a)
		}
	}
	if n := len(activity.Activities) + 1; len(labels) != n || len(names) != n {
		t.Errorf("%d labels with %d names, want %d", len(labels), len(names), n)
	}
}

func TestAnswers(t *testing.T) {
	s := remotetest.New(t, nil)
	for _, l := range labels {
		a := l.activity
		s.Set(remotetest.Activity(l.name))
		r, x, err := ask(t, config(s.URL))
		if err != nil || r.Activity != a || r.Second != "" {
			t.Errorf("%s: %+v, %v", a, r, err)
		}
		if want := (Exchange{OK, 200, 1500, 12, image.Pt(640, 360)}); x != want {
			t.Errorf("exchange %+v, want %+v", x, want)
		}
	}
	// A gateway's bearer token instead of a key.
	c := config(s.URL)
	c.Key, c.AuthToken = "", remotetest.Key
	if r, _, err := ask(t, c); err != nil {
		t.Errorf("with a token: %+v, %v", r, err)
	}
}

// The activities have to agree with what the model said that it sees.
func TestWhatCounts(t *testing.T) {
	s := remotetest.New(t, nil)
	for _, c := range []struct {
		layout string
		code   bool
		answer []string
		want   string // "" if the answer is of no use
	}{
		{"side_by_side", true, []string{"coding", "gaming"}, "software_development + gaming"},
		{"side_by_side", false, []string{"gaming", "coding"}, "gaming + software_development"},
		// Unknown and repeated names.
		{"side_by_side", false, []string{"gaming", "unknown"}, "gaming"},
		{"side_by_side", false, []string{"unknown", "gaming"}, "gaming"},
		{"side_by_side", false, []string{"unknown", "unknown"}, "unknown"},
		{"side_by_side", false, []string{"shell_commands", "shell_commands"}, "terminal"},
		{"side_by_side", false, []string{"gaming"}, "gaming"},
		// Only windows side by side can have two; otherwise the first counts.
		{"overlapping", false, []string{"gaming", "shell_commands"}, "gaming"},
		{"overlapping", true, []string{"gaming", "shell_commands"}, "gaming"},
		{"overlapping", false, []string{"unknown", "gaming"}, "unknown"},
		{"single", false, []string{"web_browsing", "gaming"}, "web_browsing"},
		// Code in a terminal is never just a terminal.
		{"single", true, []string{"shell_commands"}, "software_development"},
		{"single", false, []string{"shell_commands"}, "terminal"},
		{"side_by_side", true, []string{"shell_commands", "gaming"}, "software_development + gaming"},
		{"side_by_side", true, []string{"gaming", "shell_commands"}, "gaming + software_development"},
		{"side_by_side", true, []string{"shell_commands", "shell_commands"}, "software_development"},
		{"side_by_side", true, []string{"coding", "shell_commands"}, "software_development + terminal"},
		{"single", true, []string{"gaming"}, "gaming"},
		// Of no use.
		{"side_by_side", false, []string{"gaming", "shell_commands", "messaging"}, ""},
		{"side_by_side", false, []string{"shell_commands", "shell_commands", "shell_commands"}, ""},
		{"side_by_side", false, []string{"gaming", "sleeping"}, ""},
		{"overlapping", false, []string{"gaming", "sleeping"}, ""},
		{"side_by_side", false, []string{"sleeping", "sleeping"}, ""},
		{"single", false, []string{"terminal"}, ""}, // our name, not the model's
		{"single", false, []string{}, ""},
		{"single", false, nil, ""},
		{"tiled", false, []string{"gaming"}, ""},
		{"", false, []string{"gaming"}, ""},
	} {
		s.Set(remotetest.Answer(c.layout, c.code, c.answer...))
		r, x, err := ask(t, config(s.URL))
		if r.Names() != c.want || (err != nil) != (c.want == "") || (x.Outcome == Invalid) != (c.want == "") {
			t.Errorf("%s, %v, %q: %q, %v, %s; want %q", c.layout, c.code, c.answer, r.Names(), err, x.Outcome, c.want)
		}
	}
}

func TestConfidence(t *testing.T) {
	s := remotetest.New(t, nil)
	c, floor := config(s.URL), 0.6
	c.Confidence = &floor
	for rest, want := range map[string]string{
		`["gaming"],"confidence":0.6}`:  "gaming",
		`["gaming"],"confidence":0.59}`: "unknown",
		`["gaming"],"confidence":1.5}`:  "",
		`["gaming"]}`:                   "",
		// One confidence, for the whole answer.
		`["gaming","shell_commands"],"confidence":0.6}`:  "gaming + terminal",
		`["gaming","shell_commands"],"confidence":0.59}`: "unknown",
	} {
		answer := `{"layout":"side_by_side","terminal_shows_code":false,"activities":` + rest
		s.Set(remotetest.Message(answer, "end_turn"))
		r, _, err := ask(t, c)
		if r.Names() != want || (err != nil) != (want == "") {
			t.Errorf("%s: %+v, %v", answer, r, err)
		}
	}
	body := s.Requests()[0].Raw
	if !strings.Contains(string(body), `"activities","confidence"]`) || !strings.Contains(string(body), "from 0 to 1") {
		t.Errorf("the confidence is not asked for: %s", body)
	}
}

func TestFailures(t *testing.T) {
	elsewhere := remotetest.New(t, remotetest.Activity("gaming"))
	s := remotetest.New(t, nil)
	good := `{"layout":"single","terminal_shows_code":false,"activities":["gaming"]}`
	for name, c := range map[string]struct {
		reply  http.HandlerFunc
		want   Outcome
		status int
		tokens int64
		text   string
	}{
		"refusal":          {remotetest.Message("", "refusal"), Refused, 200, 1500, "refused"},
		"cut short":        {remotetest.Message(good, "max_tokens"), Invalid, 200, 1500, "did not finish"},
		"schema":           {remotetest.Message(good, "schema_enforcement_failed"), Invalid, 200, 1500, "did not finish"},
		"another stop":     {remotetest.Message(good, "something_new"), Invalid, 200, 1500, "did not finish"},
		"no stop":          {remotetest.Message(good, ""), Invalid, 200, 1500, "did not finish"},
		"another activity": {remotetest.Activity("sleeping"), Invalid, 200, 1500, "not one or two of"},
		"one name":         {remotetest.Message(`{"layout":"single","terminal_shows_code":false,"activities":"gaming"}`, "end_turn"), Invalid, 200, 1500, "not one or two of"},
		"the old shape":    {remotetest.Message(`{"activity":"gaming"}`, "end_turn"), Invalid, 200, 1500, "not one or two of"},
		"no layout":        {remotetest.Message(`{"terminal_shows_code":false,"activities":["gaming"]}`, "end_turn"), Invalid, 200, 1500, "not one or two of"},
		"no word on code":  {remotetest.Message(`{"layout":"single","activities":["gaming"]}`, "end_turn"), Invalid, 200, 1500, "not one or two of"},
		"not JSON":         {remotetest.Message("gaming", "end_turn"), Invalid, 200, 1500, "not one or two of"},
		"empty":            {remotetest.Message("", "end_turn"), Invalid, 200, 1500, "not one or two of"},
		"malformed": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content": [`))
		}, Invalid, 200, 0, ""},
		"a web page": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html>Welcome</html>`))
		}, Invalid, 200, 0, ""},
		"bad request":  {remotetest.Status(400, "thinking is not supported"), Failed, 400, 0, "HTTP status 400"},
		"unauthorized": {remotetest.Status(401, "no"), Failed, 401, 0, "check the key"},
		"rate limited": {remotetest.Status(429, "slow down"), RateLimited, 429, 0, "HTTP status 429"},
		"broken":       {remotetest.Status(500, "oops"), Failed, 500, 0, "HTTP status 500"},
		"overloaded":   {remotetest.Status(529, "busy"), Failed, 529, 0, "HTTP status 529"},
		// The picture does not follow a redirect to somewhere else.
		"redirect": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}, Failed, 307, 0, "HTTP status 307"},
	} {
		s.Set(c.reply)
		before := len(s.Requests())
		r, x, err := ask(t, config(s.URL))
		e, ok := errors.AsType[*Error](err)
		if !ok || e.Outcome != c.want || r != (activity.Result{}) || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%s: %+v, %v; want %s", name, r, err, c.want)
		}
		if x.Outcome != c.want || x.Status != c.status || x.InputTokens != c.tokens {
			t.Errorf("%s: exchange %+v", name, x)
		}
		if n := len(s.Requests()) - before; n != 1 {
			t.Errorf("%s: %d attempts", name, n)
		}
	}
	if n := len(elsewhere.Requests()); n != 0 {
		t.Errorf("followed %d redirects", n)
	}
}

func TestTheKeyIsNotRepeated(t *testing.T) {
	s := remotetest.New(t, nil)
	c := config(s.URL)
	c.Key = "secret-and-wrong"
	_, _, err := ask(t, c)
	e, ok := errors.AsType[*Error](err)
	if !ok || e.Detail == "" || strings.Contains(e.Error()+e.Detail, c.Key) || !strings.Contains(e.Detail, "invalid key") {
		t.Errorf("%v; %+v", err, e)
	}
	if got := s.Requests()[0].Header.Get("Authorization"); got != "Bearer "+c.Key {
		t.Errorf("signed in with %q", got)
	}
}

func TestUnreachable(t *testing.T) {
	_, x, err := ask(t, config("http://127.0.0.1:1"))
	if x.Outcome != Failed || err == nil || !strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "http://") {
		t.Errorf("%+v, %v", x, err)
	}
}

func TestSlow(t *testing.T) {
	s := remotetest.New(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	c := config(s.URL)
	c.Timeout = 50 * time.Millisecond
	if _, x, err := ask(t, c); x.Outcome != TimedOut || err == nil || err.Error() != "no answer within 50ms" {
		t.Errorf("%+v, %v", x, err)
	}
	// Stopping the camera does not wait for the answer.
	ctx, cancel := context.WithCancel(t.Context())
	cl := New(config(s.URL), Options{})
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := cl.Classify(ctx, screen(64, 64)); !errors.Is(err, context.Canceled) {
		t.Errorf("stopped: %v", err)
	}
}

func TestEncode(t *testing.T) {
	for _, c := range []struct{ sw, sh, w, h, ww, wh int }{
		{1920, 1080, 1280, 720, 1280, 720},
		{1920, 1080, 320, 180, 320, 180},
		{1920, 1200, 1280, 720, 1152, 720},
		{3440, 1440, 1280, 720, 1280, 536},
		{640, 360, 1280, 720, 640, 360}, // never larger
		{2000, 2, 320, 180, 320, 1},
	} {
		b, size, err := encode(screen(c.sw, c.sh), c.w, c.h)
		if err != nil {
			t.Fatal(err)
		}
		m, err := jpeg.Decode(bytes.NewReader(b))
		if err != nil || m.Bounds().Size() != size || size != image.Pt(c.ww, c.wh) {
			t.Errorf("%+v: %v, %v", c, size, err)
			continue
		}
		if c.sh < 10 {
			continue
		}
		// All of the screen, without the bars around it.
		for x, want := range map[int]color.RGBA{1: {200, 0, 0, 255}, c.ww - 2: {0, 0, 200, 255}} {
			r, g, b, _ := m.At(x, 1).RGBA()
			for i, v := range []uint32{r >> 8, g >> 8, b >> 8} {
				if d := int(v) - int([]uint8{want.R, want.G, want.B}[i]); d < -25 || d > 25 {
					t.Errorf("%+v at %d: %v, want %v", c, x, m.At(x, 1), want)
					break
				}
			}
		}
	}
	if _, _, err := encode(activity.Frame{}, 100, 100); err == nil {
		t.Error("no picture accepted")
	}
}
