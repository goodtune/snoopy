package activity

import (
	"bytes"
	"errors"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png" // for DecodePicture
)

// maxPicture bounds pictures from files, in pixels.
const maxPicture = 100_000_000

// FrameOf turns any picture into one as the camera has it: a decoded JPEG
// with even sides, without transparency.
func FrameOf(m image.Image) (Frame, error) {
	b := m.Bounds()
	even := image.Rect(0, 0, b.Dx()&^1, b.Dy()&^1)
	if even.Empty() {
		return Frame{}, errors.New("the picture is too small")
	}
	rgb := image.NewRGBA(even)
	draw.Draw(rgb, even, image.White, image.Point{}, draw.Src)
	draw.Draw(rgb, even, m, b.Min, draw.Over)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, rgb, &jpeg.Options{Quality: 90}); err != nil {
		return Frame{}, err
	}
	d, err := jpeg.Decode(&buf)
	if err != nil {
		return Frame{}, err
	}
	y, ok := d.(*image.YCbCr)
	if !ok {
		return Frame{}, errors.New("unexpected colours")
	}
	return Frame{Image: y, Rect: y.Rect}, nil
}

// DecodePicture reads a JPEG or PNG file for FrameOf.
func DecodePicture(b []byte) (image.Image, error) {
	c, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	if c.Width*c.Height > maxPicture {
		return nil, errors.New("the picture is too large")
	}
	m, _, err := image.Decode(bytes.NewReader(b))
	return m, err
}
