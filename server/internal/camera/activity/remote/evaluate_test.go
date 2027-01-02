package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "golang.org/x/image/webp"

	"snoopy/internal/camera/activity"
)

// Prices of Claude Haiku 5.5 in US dollars per token, for prompts of up to
// 100,000 tokens (December 2026).
const (
	inputPrice  = 0.10 / 1e6
	outputPrice = 0.50 / 1e6
)

// TestEvaluateRemote prints how the remote model does on labelled pictures at
// three sizes, how long it takes and what it costs. IT SENDS EVERY PICTURE
// ONCE FOR EACH SIZE AND COSTS MONEY (about 0.03 US dollars for 100 pictures),
// so it runs only if it is given pictures and a key:
//
// A picture has one label. If the model names two activities, it is right if the
// label is one of them; the table says how often it named two.
//
//   - SNOOPY_TEST_ACTIVITY_IMAGES: a directory for each activity, and one
//     called unknown, with pictures of whole screens (JPEG, PNG or WebP);
//     testdata/screens/render.js makes a few synthetic ones
//   - SNOOPY_TEST_ACTIVITY_REMOTE_KEY, or else ANTHROPIC_API_KEY
//   - SNOOPY_TEST_ACTIVITY_REMOTE_URL and _MODEL, if not the defaults
//   - SNOOPY_TEST_ACTIVITY_REMOTE_SIZES, if not 1280x720,640x360,320x180
func TestEvaluateRemote(t *testing.T) {
	root, key := os.Getenv("SNOOPY_TEST_ACTIVITY_IMAGES"), cmp.Or(os.Getenv("SNOOPY_TEST_ACTIVITY_REMOTE_KEY"), os.Getenv("ANTHROPIC_API_KEY"))
	if root == "" || key == "" {
		t.Skip("SNOOPY_TEST_ACTIVITY_IMAGES and SNOOPY_TEST_ACTIVITY_REMOTE_KEY are not both set")
	}
	type picture struct {
		name  string
		want  activity.Activity
		frame activity.Frame
	}
	var pictures []picture
	for _, want := range append(activity.Activities[:], activity.Unknown) {
		files, _ := filepath.Glob(filepath.Join(root, string(want), "*"))
		for _, f := range files {
			b, err := os.ReadFile(f) //nolint:gosec // a test picture
			if err != nil {
				t.Fatal(err)
			}
			m, err := activity.DecodePicture(b)
			if err != nil {
				t.Fatal(f, err)
			}
			frame, err := activity.FrameOf(m)
			if err != nil {
				t.Fatal(f, err)
			}
			pictures = append(pictures, picture{string(want) + "/" + filepath.Base(f), want, frame})
		}
	}
	if len(pictures) == 0 {
		t.Fatal("there are no pictures in " + root)
	}
	var table strings.Builder
	table.WriteString("\n| Size | Activities: right | unknown | wrong | Others: right | wrong | Two activities | Failed | Median | p95 | Input tokens | Output tokens | $ per request | $ per hour at 5 s |\n" +
		"| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	total := 0.0
	for _, size := range strings.Split(cmp.Or(os.Getenv("SNOOPY_TEST_ACTIVITY_REMOTE_SIZES"), "1280x720,640x360,320x180"), ",") {
		c := Config{URL: cmp.Or(os.Getenv("SNOOPY_TEST_ACTIVITY_REMOTE_URL"), DefaultURL), Key: key,
			Model: cmp.Or(os.Getenv("SNOOPY_TEST_ACTIVITY_REMOTE_MODEL"), DefaultModel), Timeout: 30 * time.Second}
		if _, err := fmt.Sscanf(size, "%dx%d", &c.Width, &c.Height); err != nil {
			t.Fatalf("size %q: %v", size, err)
		}
		var (
			x                                                   Exchange
			input, output                                       int64
			right, unknown, wrong, rejected, taken, two, failed int
			took                                                []time.Duration
		)
		cl := New(c, Options{Begin: func(ctx context.Context) (context.Context, func(Exchange)) {
			return ctx, func(now Exchange) { x = now }
		}})
		for _, p := range pictures {
			r, err := cl.Classify(t.Context(), p.frame)
			input, output = input+x.InputTokens, output+x.OutputTokens
			if err != nil {
				detail := ""
				if e, ok := errors.AsType[*Error](err); ok {
					detail = e.Detail
				}
				t.Logf("%s, %s: %v %s", size, p.name, err, detail)
				if failed++; failed >= 5 && len(took) == 0 {
					t.Fatal("nothing works; giving up")
				}
				continue
			}
			took = append(took, r.Inference)
			if r.Second != "" {
				two++
			}
			switch {
			case p.want == activity.Unknown && r.Activity == p.want:
				rejected++
			case p.want == activity.Unknown:
				taken++
			case r.Activity == p.want || r.Second == p.want:
				right++
			case r.Activity == activity.Unknown:
				unknown++
			default:
				wrong++
			}
			if r.Activity != p.want || r.Second != "" {
				t.Logf("%s, %s: %s", size, p.name, r.Names())
			}
		}
		_ = cl.Close()
		if len(took) == 0 {
			t.Fatal("no answers at " + size)
		}
		slices.Sort(took)
		n := float64(len(pictures))
		cost := float64(input)*inputPrice + float64(output)*outputPrice
		total += cost
		fmt.Fprintf(&table, "| %s | %d | %d | %d | %d | %d | %d | %d | %v | %v | %.0f | %.0f | %.6f | %.3f |\n", size, right, unknown, wrong, rejected, taken, two, failed,
			took[len(took)/2].Round(time.Millisecond), took[len(took)*95/100].Round(time.Millisecond),
			float64(input)/n, float64(output)/n, cost/n, cost/n*720)
	}
	t.Logf("%d pictures, %.4f US dollars at the prices of %s%s", len(pictures), total, DefaultModel, table.String())
}
