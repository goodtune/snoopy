package camera

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

// maxPixels bounds a decoded picture: any local user can send one.
const maxPixels = 64 << 20

// newCanvas returns a black 4:2:0 picture (full range, as in JPEG).
func newCanvas(w, h int) *image.YCbCr {
	c := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	fill(c.Cb, 128)
	fill(c.Cr, 128)
	return c
}

func fill(b []byte, v byte) {
	for i := range b {
		b[i] = v
	}
}

func cloneCanvas(c *image.YCbCr) *image.YCbCr {
	d := *c
	d.Y, d.Cb, d.Cr = bytes.Clone(c.Y), bytes.Clone(c.Cb), bytes.Clone(c.Cr)
	return &d
}

// decodeOnto decodes a JPEG and fits it onto a new w x h canvas, keeping
// its shape: a camera's picture never changes size, whatever the screen
// does. It also returns where on the canvas the picture is.
func decodeOnto(b []byte, w, h int) (*image.YCbCr, image.Rectangle, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return nil, image.Rectangle{}, err
	}
	if cfg.Width < 2 || cfg.Height < 2 || cfg.Width > maxPixels/cfg.Height {
		return nil, image.Rectangle{}, fmt.Errorf("unusable size %dx%d", cfg.Width, cfg.Height)
	}
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, image.Rectangle{}, err
	}
	dst := newCanvas(w, h)
	r := fitRect(cfg.Width, cfg.Height, w, h)
	switch src := img.(type) {
	case *image.YCbCr:
		cw, ch := chromaSize(src)
		scalePlane(dst.Y[dst.YOffset(r.Min.X, r.Min.Y):], dst.YStride, r.Dx(), r.Dy(), src.Y, src.YStride, cfg.Width, cfg.Height)
		o := dst.COffset(r.Min.X, r.Min.Y)
		scalePlane(dst.Cb[o:], dst.CStride, r.Dx()/2, r.Dy()/2, src.Cb, src.CStride, cw, ch)
		scalePlane(dst.Cr[o:], dst.CStride, r.Dx()/2, r.Dy()/2, src.Cr, src.CStride, cw, ch)
	case *image.Gray:
		scalePlane(dst.Y[dst.YOffset(r.Min.X, r.Min.Y):], dst.YStride, r.Dx(), r.Dy(), src.Pix, src.Stride, cfg.Width, cfg.Height)
	default:
		return nil, image.Rectangle{}, fmt.Errorf("unsupported JPEG colours (%T)", img)
	}
	return dst, r, nil
}

func chromaSize(m *image.YCbCr) (int, int) {
	w, h := m.Rect.Dx(), m.Rect.Dy()
	switch m.SubsampleRatio {
	case image.YCbCrSubsampleRatio422:
		return (w + 1) / 2, h
	case image.YCbCrSubsampleRatio420:
		return (w + 1) / 2, (h + 1) / 2
	case image.YCbCrSubsampleRatio440:
		return w, (h + 1) / 2
	case image.YCbCrSubsampleRatio411:
		return (w + 3) / 4, h
	case image.YCbCrSubsampleRatio410:
		return (w + 3) / 4, (h + 1) / 2
	}
	return w, h
}

// fitRect centres a sw x sh picture on a w x h canvas as large as it fits,
// on even coordinates (4:2:0).
func fitRect(sw, sh, w, h int) image.Rectangle {
	fw, fh := w, sh*w/sw
	if fh > h {
		fw, fh = sw*h/sh, h
	}
	fw, fh = max(fw&^1, 2), max(fh&^1, 2)
	x, y := ((w-fw)/2)&^1, ((h-fh)/2)&^1
	return image.Rect(x, y, x+fw, y+fh)
}

// scalePlane resamples one plane (bilinear, 8-bit weights).
func scalePlane(dst []byte, dstStride, dw, dh int, src []byte, srcStride, sw, sh int) {
	if dw == sw && dh == sh {
		for y := range dh {
			copy(dst[y*dstStride:y*dstStride+dw], src[y*srcStride:])
		}
		return
	}
	type pos struct{ a, b, w int }
	axis := func(d, s int) []pos {
		p := make([]pos, d)
		for i := range p {
			// The centre of destination pixel i in source pixels, in 1/256.
			c := max(((2*i+1)*s*256/d-256)/2, 0)
			a := min(c>>8, s-1)
			p[i] = pos{a, min(a+1, s-1), c & 255}
		}
		return p
	}
	xs, ys := axis(dw, sw), axis(dh, sh)
	for y, py := range ys {
		r0, r1 := src[py.a*srcStride:], src[py.b*srcStride:]
		row := dst[y*dstStride : y*dstStride+dw]
		for x, px := range xs {
			top := int(r0[px.a])*(256-px.w) + int(r0[px.b])*px.w
			bot := int(r1[px.a])*(256-px.w) + int(r1[px.b])*px.w
			row[x] = byte((top*(256-py.w) + bot*py.w + 1<<15) >> 16)
		}
	}
}

// textMask renders s, scale times the size of the 7x13 font.
func textMask(s string, scale int) *image.Alpha {
	face := basicfont.Face7x13
	w := font.MeasureString(face, s).Ceil()
	small := image.NewAlpha(image.Rect(0, 0, w, face.Height))
	d := font.Drawer{Dst: small, Src: image.NewUniform(color.Alpha{A: 255}), Face: face, Dot: fixed.P(0, face.Ascent)}
	d.DrawString(s)
	big := image.NewAlpha(image.Rect(0, 0, w*scale, face.Height*scale))
	for y := range big.Rect.Dy() {
		for x := range big.Rect.Dx() {
			big.Pix[y*big.Stride+x] = small.Pix[(y/scale)*small.Stride+x/scale]
		}
	}
	return big
}

// drawText writes s in white on a dark box whose top left corner is at x, y.
func drawText(c *image.YCbCr, x, y, scale int, s string) {
	m := textMask(s, scale)
	pad := 3 * scale
	box := image.Rect(x, y, x+m.Rect.Dx()+2*pad, y+m.Rect.Dy()+2*pad).Intersect(c.Rect)
	for py := box.Min.Y; py < box.Max.Y; py++ {
		for px := box.Min.X; px < box.Max.X; px++ {
			v := byte(24)
			if p := image.Pt(px-x-pad, py-y-pad); p.In(m.Rect) && m.Pix[p.Y*m.Stride+p.X] != 0 {
				v = 240
			}
			c.Y[c.YOffset(px, py)] = v
			o := c.COffset(px, py)
			c.Cb[o], c.Cr[o] = 128, 128
		}
	}
}

// slate is a plain picture with a message, shown when there is no screen to
// show, so that a quiet camera is never mistaken for a quiet screen.
func slate(w, h int, msg string) *image.YCbCr {
	c := newCanvas(w, h)
	fill(c.Y, 24)
	scale := max(h/180, 1)
	m := textMask(msg, scale)
	drawText(c, max((w-m.Rect.Dx())/2-3*scale, 0), (h-m.Rect.Dy())/2, scale, msg)
	return c
}

// stamp writes the camera's name and the time in the bottom left corner.
func stamp(c *image.YCbCr, text string) {
	scale := max(c.Rect.Dy()/540, 1)
	drawText(c, 0, c.Rect.Dy()-(13+6)*scale, scale, text)
}

// limitedY and limitedC convert JPEG's full range to video range.
var limitedY, limitedC = func() (y, c [256]byte) {
	for i := range 256 {
		y[i] = byte(16 + (i*219+127)/255)
		c[i] = byte(128 + (i-128)*224/255)
	}
	return y, c
}()

// rawI420 packs the canvas for the encoder into buf.
func rawI420(c *image.YCbCr, buf []byte) []byte {
	buf = buf[:0]
	for _, v := range c.Y {
		buf = append(buf, limitedY[v])
	}
	for _, p := range [][]byte{c.Cb, c.Cr} {
		for _, v := range p {
			buf = append(buf, limitedC[v])
		}
	}
	return buf
}

// jpegOf encodes the canvas as a still.
func jpegOf(c *image.YCbCr) ([]byte, error) {
	var b bytes.Buffer
	err := jpeg.Encode(&b, c, &jpeg.Options{Quality: 85})
	return b.Bytes(), err
}
