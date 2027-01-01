package modeldir

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"snoopy/internal/camera/activity"
)

// preprocessing fills in how the model wants its pictures: as asked for, or
// as its preprocessor_config.json says. It never guesses, because a mistake
// only shows as bad results.
func preprocessing(s Spec, m *activity.Model) error {
	fixed := m.Size // by the image encoder, or 0
	m.Crop = activity.Center
	var known struct{ size, interpolation, mean, std bool }
	known.size = fixed != 0
	if s.Preprocessor != "" {
		src, err := s.read(s.Preprocessor)
		if err != nil {
			return err
		}
		if err := preprocessorConfig(src.data, m); err != nil {
			return fmt.Errorf("%s: %w", s.Preprocessor, err)
		}
		m.Files = append(m.Files, src.file)
		known.size, known.interpolation, known.mean, known.std = true, true, true, true
	}
	if s.Size != 0 {
		m.Size, known.size = s.Size, true
	}
	if s.Interpolation != "" {
		m.Interpolation, known.interpolation = s.Interpolation, true
	}
	if s.Crop != "" {
		m.Crop = s.Crop
	}
	if s.Mean != nil {
		m.Mean, known.mean = *s.Mean, true
	}
	if s.Std != nil {
		m.Std, known.std = *s.Std, true
	}
	if !known.size || !known.interpolation || !known.mean || !known.std {
		return errors.New("how the model wants its pictures is not known: give --preprocessor, or --interp, --mean, --std and, unless the image encoder has a fixed size, --size")
	}
	if fixed != 0 && m.Size != fixed {
		return fmt.Errorf("the image encoder takes pictures of %d pixels, not %d", fixed, m.Size)
	}
	return nil
}

// extent is a size in preprocessor_config.json: a number, an object with
// shortest_edge, or one with height and width.
type extent struct {
	side  int
	exact bool // both sides were given
}

func (e *extent) UnmarshalJSON(b []byte) error {
	if json.Unmarshal(b, &e.side) == nil {
		return nil
	}
	var o struct {
		Edge   int `json:"shortest_edge"`
		Height int `json:"height"`
		Width  int `json:"width"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	if e.side = o.Edge; e.side == 0 && o.Height == o.Width {
		e.side, e.exact = o.Height, true
	}
	if e.side == 0 {
		return fmt.Errorf("unsupported size %s", b)
	}
	return nil
}

func preprocessorConfig(b []byte, m *activity.Model) error {
	var c struct {
		Resize    *bool       `json:"do_resize"`
		Rescale   *bool       `json:"do_rescale"`
		Factor    *float64    `json:"rescale_factor"`
		Normalize *bool       `json:"do_normalize"`
		Crop      *bool       `json:"do_center_crop"`
		Mean      *[3]float32 `json:"image_mean"`
		Std       *[3]float32 `json:"image_std"`
		Resample  int         `json:"resample"` // PIL's numbers
		Size      *extent     `json:"size"`
		CropSize  *extent     `json:"crop_size"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return err
	}
	no := func(b *bool) bool { return b != nil && !*b }
	if no(c.Resize) || no(c.Rescale) || c.Factor != nil && math.Abs(*c.Factor*255-1) > 1e-6 {
		return errors.New("only pictures that are resized and scaled by 1/255 are supported")
	}
	switch c.Resample {
	case 2:
		m.Interpolation = activity.Bilinear
	case 3:
		m.Interpolation = activity.Bicubic
	default:
		return fmt.Errorf("unsupported resample %d", c.Resample)
	}
	switch {
	case no(c.Normalize):
		m.Mean, m.Std = [3]float32{}, [3]float32{1, 1, 1}
	case c.Mean == nil || c.Std == nil:
		return errors.New("image_mean and image_std are required")
	default:
		m.Mean, m.Std = *c.Mean, *c.Std
	}
	if c.Size == nil {
		return errors.New("size is required")
	}
	m.Size = c.Size.side
	switch {
	case c.Size.exact:
		m.Crop = activity.Squash // and then there is nothing left to crop
	case no(c.Crop):
		return errors.New("pictures that are neither cropped nor made square are not supported")
	default:
		m.Crop = activity.Center
	}
	if c.CropSize != nil && !no(c.Crop) && c.CropSize.side != m.Size {
		return fmt.Errorf("unsupported: resized to %d but cropped to %d", m.Size, c.CropSize.side)
	}
	return nil
}
