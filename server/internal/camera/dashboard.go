package camera

import (
	"fmt"
	"image"
	"strings"
	"time"
)

// panels are the items the dashboard can show, in their usual order.
var panels = []string{"uptime", "temperature", "cpu", "memory", "disk", "network", "users"}

// row is one line of the dashboard.
type row struct {
	label, value string
	bar          float64 // 0-1; below 0 for none
}

// dashboard draws what the camera shows when nobody is using the computer:
// why, and how the computer is doing.
func dashboard(w, h int, headline, text string, show []string, m metrics, visits []visit, now time.Time) *image.YCbCr {
	c := newCanvas(w, h)
	fill(c.Y, 24)
	unit := max(h/360, 1) // the scale of ordinary text
	x, y := 24*unit, 16*unit
	drawText(c, x-6*unit, y, 2*unit, headline)
	y += 36 * unit
	if text != "" {
		drawText(c, x-3*unit, y, unit, text)
	}
	y += 28 * unit

	var left []row
	users := false
	for _, p := range show {
		if p == "users" {
			users = true
			continue
		}
		left = append(left, panelRows(p, m)...)
	}
	right := x
	if len(left) > 0 {
		right = w * 58 / 100
		barW := right - x - 24*unit
		ly := y
		for _, r := range left {
			drawText(c, x-3*unit, ly, unit, fmt.Sprintf("%-12s %s", r.label, r.value))
			if r.bar >= 0 {
				drawBar(c, image.Rect(x, ly+19*unit, x+barW, ly+23*unit), r.bar)
				ly += 10 * unit
			}
			ly += 24 * unit
		}
	}
	if users {
		drawText(c, right-3*unit, y, unit, "Recent users")
		uy := y + 24*unit
		for i := len(visits) - 1; i >= 0 && i >= len(visits)-8; i-- {
			drawText(c, right-3*unit, uy, unit, visitLine(visits[i], now))
			uy += 20 * unit
		}
		if len(visits) == 0 {
			drawText(c, right-3*unit, uy, unit, "Nobody yet")
		}
	}
	return c
}

func panelRows(name string, m metrics) []row {
	const unknown = "not available"
	share := func(used, total uint64) row {
		if total == 0 {
			return row{value: unknown, bar: -1}
		}
		f := float64(used) / float64(total)
		return row{value: fmt.Sprintf("%.0f%%, %s of %s", f*100, size(used), size(total)), bar: f}
	}
	r := row{value: unknown, bar: -1}
	switch name {
	case "uptime":
		r.label = "Uptime"
		if m.uptime > 0 {
			r.value = span(m.uptime)
		}
	case "temperature":
		r.label = "Temperature"
		if m.temp > 0 {
			r.value = fmt.Sprintf("%.0f C", m.temp)
		}
	case "cpu":
		r.label = "Processor"
		if m.cpu >= 0 {
			r.value, r.bar = fmt.Sprintf("%.0f%% of %d cores, load %s", m.cpu*100, m.cores, m.load), m.cpu
		}
	case "memory":
		r = share(m.memUsed, m.memTotal)
		r.label = "Memory"
	case "disk":
		r = share(m.diskUsed, m.diskTotal)
		r.label = "Disk"
	case "network":
		return []row{
			{"Received", fmt.Sprintf("%s/s, %s since start", size(uint64(m.rx)), size(m.rxAll)), -1},
			{"Sent", fmt.Sprintf("%s/s, %s since start", size(uint64(m.tx)), size(m.txAll)), -1},
		}
	}
	return []row{r}
}

func visitLine(v visit, now time.Time) string {
	user := v.User
	if len(user) > 12 {
		user = user[:12]
	}
	from, to := v.From.In(now.Location()), v.To.In(now.Location())
	day := from.Format("Mon 2 Jan")
	if from.Format(time.DateOnly) == now.Format(time.DateOnly) {
		day = "Today"
	}
	return fmt.Sprintf("%-12s %-10s %s - %s", user, day, from.Format("15:04"), to.Format("15:04"))
}

// size writes bytes for people.
func size(n uint64) string {
	f, units := float64(n), []string{"B", "kB", "MB", "GB", "TB"}
	i := 0
	for f >= 999.5 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if f < 10 && i > 0 {
		return fmt.Sprintf("%.1f %s", f, units[i])
	}
	return fmt.Sprintf("%.0f %s", f, units[i])
}

func span(d time.Duration) string {
	days, hours, minutes := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60
	var parts []string
	if days > 0 {
		parts = append(parts, count(days, "day"))
	}
	if days > 0 || hours > 0 {
		parts = append(parts, count(hours, "hour"))
	}
	if days == 0 {
		parts = append(parts, count(minutes, "minute"))
	}
	return strings.Join(parts, " ")
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

func drawBar(c *image.YCbCr, r image.Rectangle, share float64) {
	r = r.Intersect(c.Rect)
	full := r.Min.X + int(float64(r.Dx())*min(max(share, 0), 1))
	for y := r.Min.Y; y < r.Max.Y; y++ {
		row := c.Y[c.YOffset(r.Min.X, y):]
		for x := range r.Dx() {
			if r.Min.X+x < full {
				row[x] = 190
			} else {
				row[x] = 64
			}
		}
	}
}
