package camera

import (
	"image"
	"math"
	"time"
)

const (
	motionCols = 64
	motionRows = 36
	// motionDelta is how much a cell's average brightness (0-255) must
	// change to count: above JPEG noise, below a typed character.
	motionDelta = 5
)

// motion decides whether anything is happening on the screen, by comparing
// the average brightness of 64x36 cells between consecutive pictures.
type motion struct {
	need int           // changed cells that count as motion
	hold time.Duration // how long motion lasts after the last change

	prev  []byte
	until time.Time
}

// newMotion takes the share of the screen, in percent, that has to change.
func newMotion(percent float64, hold time.Duration) *motion {
	return &motion{need: max(int(math.Ceil(percent/100*motionCols*motionRows)), 1), hold: hold}
}

// screen feeds the part of the canvas that shows the desktop.
func (m *motion) screen(c *image.YCbCr, r image.Rectangle, now time.Time) {
	cells := make([]byte, motionCols*motionRows)
	for row := range motionRows {
		y0, y1 := r.Min.Y+row*r.Dy()/motionRows, r.Min.Y+(row+1)*r.Dy()/motionRows
		for col := range motionCols {
			x0, x1 := r.Min.X+col*r.Dx()/motionCols, r.Min.X+(col+1)*r.Dx()/motionCols
			sum, n := 0, 0
			for y := y0; y < y1; y++ {
				for _, v := range c.Y[c.YOffset(x0, y) : c.YOffset(x0, y)+x1-x0] {
					sum += int(v)
				}
				n += x1 - x0
			}
			if n > 0 {
				cells[row*motionCols+col] = byte(sum / n)
			}
		}
	}
	changed := 0
	for i, v := range m.prev {
		if d := int(cells[i]) - int(v); d >= motionDelta || d <= -motionDelta {
			changed++
		}
	}
	m.prev = cells
	if changed >= m.need {
		m.trigger(now)
	}
}

// trigger reports activity seen some other way (someone logged in).
func (m *motion) trigger(now time.Time) { m.until = now.Add(m.hold) }

// stop ends motion at once: nobody is there to cause it.
func (m *motion) stop() { m.until = time.Time{} }

// reset forgets the last picture, so the next one is not compared with it.
func (m *motion) reset() { m.prev = nil }

func (m *motion) active(now time.Time) bool { return now.Before(m.until) }
