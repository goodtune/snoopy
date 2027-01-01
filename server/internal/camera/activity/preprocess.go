package activity

import (
	"errors"
	"image"
	"math"
)

// preprocessor turns the picture of a screen into what the image encoder was
// trained on: resized with a widening filter (as PIL and torchvision do when
// shrinking, so that text does not turn into noise), cropped to the middle,
// RGB. (Or not cropped, if the model wants it like that.) It resizes the brightness and colour planes as they are and converts
// only the small result, and reuses all its memory.
type preprocessor struct {
	size   int
	squash bool // the whole picture, whatever its shape
	kernel func(float64) float64
	radius float64
	lut    [3][256]float32 // value of a channel's byte in the tensor

	planes [3]plane
	rgb    []byte // size x size x 3
}

// plane resizes one plane of the picture.
type plane struct {
	out    []float32 // size x size
	row    []float32 // one source row, resized horizontally
	key    [4]int
	xs, ys []span
}

// span is which source samples make up one destination sample.
type span struct {
	first   int
	weights []float32
}

func newPreprocessor(m *Model) *preprocessor {
	p := &preprocessor{size: m.Size, squash: m.Crop == Squash, kernel: triangle, radius: 1, rgb: make([]byte, m.Size*m.Size*3)}
	if m.Interpolation == Bicubic {
		p.kernel, p.radius = cubic, 2
	}
	for c := range p.lut {
		for v := range p.lut[c] {
			p.lut[c][v] = (float32(v)/255 - m.Mean[c]) / m.Std[c]
		}
	}
	for i := range p.planes {
		p.planes[i] = plane{out: make([]float32, m.Size*m.Size), row: make([]float32, m.Size)}
	}
	return p
}

func triangle(x float64) float64 { return max(1-math.Abs(x), 0) }

// cubic is the Keys filter with a = -0.5, as in PIL.
func cubic(x float64) float64 {
	const a = -0.5
	switch x = math.Abs(x); {
	case x < 1:
		return ((a+2)*x-(a+3))*x*x + 1
	case x < 2:
		return (((x-5)*x+8)*x - 4) * a
	}
	return 0
}

// spans maps size destination samples to the length from offset of a source
// line of n samples. Samples outside [0, n) are left out.
func (p *preprocessor) spans(offset, length float64, n int) []span {
	scale := length / float64(p.size)
	widen := max(scale, 1)
	reach := p.radius * widen
	out := make([]span, p.size)
	for i := range out {
		centre := offset + (float64(i)+0.5)*scale
		first := max(int(centre-reach+0.5), 0)
		last := min(int(centre+reach+0.5), n)
		if first >= last { // only for lines of a sample or two
			first = min(max(int(centre), 0), n-1)
			last = first + 1
		}
		w := make([]float32, last-first)
		var sum float64
		for j := range w {
			v := p.kernel((float64(first+j) + 0.5 - centre) / widen)
			w[j] = float32(v)
			sum += v
		}
		if sum == 0 {
			w[0], sum = 1, 1
		}
		for j := range w {
			w[j] = float32(float64(w[j]) / sum)
		}
		out[i] = span{first, w}
	}
	return out
}

// crop returns where, as shares of a line of n pixels, the middle part
// begins that is used and how long it is, if the shorter side has short
// pixels. Like torchvision's Resize and CenterCrop, it works in whole pixels
// of the resized picture.
func (p *preprocessor) crop(n, short int) (offset, length float64) {
	if p.squash {
		return 0, 1
	}
	resized := p.size * n / short
	left := math.RoundToEven(float64(resized-p.size) / 2)
	return left / float64(resized), float64(p.size) / float64(resized)
}

// resize fills pl.out from a source plane of w x h samples, which belongs to
// a picture of pw x ph pixels.
func (p *preprocessor) resize(pl *plane, src []byte, stride, w, h, pw, ph int) {
	if key := [4]int{w, h, pw, ph}; key != pl.key {
		short := min(pw, ph)
		o, l := p.crop(pw, short)
		pl.xs = p.spans(o*float64(w), l*float64(w), w)
		o, l = p.crop(ph, short)
		pl.ys = p.spans(o*float64(h), l*float64(h), h)
		pl.key = key
	}
	clear(pl.out)
	lo := 0 // destination rows before this one are complete
	for y := pl.ys[0].first; y < h && lo < p.size; y++ {
		line := src[y*stride : y*stride+w]
		for x := range pl.row {
			s := &pl.xs[x]
			in := line[s.first : s.first+len(s.weights)]
			var v float32
			for j, k := range s.weights {
				v += k * float32(in[j])
			}
			pl.row[x] = v
		}
		for i := lo; i < p.size && pl.ys[i].first <= y; i++ {
			s := &pl.ys[i]
			if y >= s.first+len(s.weights) {
				if i == lo {
					lo++
				}
				continue
			}
			k := s.weights[y-s.first]
			out := pl.out[i*p.size : (i+1)*p.size]
			for x, v := range pl.row {
				out[x] += k * v
			}
		}
	}
}

// run fills p.rgb.
func (p *preprocessor) run(f Frame) error {
	m, r := f.Image, f.Rect
	if m == nil || m.SubsampleRatio != image.YCbCrSubsampleRatio420 || r.Empty() || !r.In(m.Rect) ||
		r.Min.X%2 != 0 || r.Min.Y%2 != 0 {
		return errors.New("unusable picture")
	}
	w, h := r.Dx(), r.Dy()
	yo, co := m.YOffset(r.Min.X, r.Min.Y), m.COffset(r.Min.X, r.Min.Y)
	p.resize(&p.planes[0], m.Y[yo:], m.YStride, w, h, w, h)
	p.resize(&p.planes[1], m.Cb[co:], m.CStride, (w+1)/2, (h+1)/2, w, h)
	p.resize(&p.planes[2], m.Cr[co:], m.CStride, (w+1)/2, (h+1)/2, w, h)
	ys, cbs, crs := p.planes[0].out, p.planes[1].out, p.planes[2].out
	for i, y := range ys {
		cb, cr := cbs[i]-128, crs[i]-128
		p.rgb[3*i] = clamp(y + 1.402*cr)
		p.rgb[3*i+1] = clamp(y - 0.344136*cb - 0.714136*cr)
		p.rgb[3*i+2] = clamp(y + 1.772*cb)
	}
	return nil
}

func clamp(v float32) byte { return byte(min(max(v+0.5, 0), 255)) }

// fill writes p.rgb to the encoder's input, channel by channel.
func (p *preprocessor) fill(tensor []float32) {
	n := p.size * p.size
	for c := range 3 {
		out, lut := tensor[c*n:(c+1)*n], &p.lut[c]
		for i := range out {
			out[i] = lut[p.rgb[3*i+c]]
		}
	}
}
