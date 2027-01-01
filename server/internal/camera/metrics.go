package camera

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// metrics is the state of the computer, as shown when nobody is using it.
// A nil or empty value could not be read.
type metrics struct {
	uptime    time.Duration
	load      string
	cpu       float64 // share in use, 0-1; below 0 if unknown
	cores     int
	memUsed   uint64
	memTotal  uint64
	diskUsed  uint64
	diskTotal uint64
	temp      float64 // hottest sensor, Celsius; 0 if there is none
	rx, tx    float64 // bytes a second
	rxAll     uint64  // since boot
	txAll     uint64
}

// collector reads metrics from /proc and /sys (under root in tests).
type collector struct {
	root string

	at        time.Time
	busy, all uint64
	rx, tx    uint64
}

func (c *collector) read(name string) string {
	b, err := os.ReadFile(filepath.Join(c.root, name))
	if err != nil {
		return ""
	}
	return string(b)
}

func number(s string) uint64 {
	n, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return n
}

// collect reads the metrics. Rates are averages since the last call.
func (c *collector) collect(now time.Time) metrics {
	m := metrics{cpu: -1}
	if f := strings.Fields(c.read("proc/uptime")); len(f) > 0 {
		s, _ := strconv.ParseFloat(f[0], 64)
		m.uptime = time.Duration(s * float64(time.Second))
	}
	if f := strings.Fields(c.read("proc/loadavg")); len(f) > 0 {
		m.load = f[0]
	}
	secs := now.Sub(c.at).Seconds()
	known := !c.at.IsZero() && secs > 0
	c.at = now

	var busy, all uint64
	for line := range strings.Lines(c.read("proc/stat")) {
		f := strings.Fields(line)
		if len(f) < 6 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			m.cores++
			continue
		}
		// user nice system idle iowait irq softirq steal; guest time is
		// already in user.
		for i, v := range f[1:min(len(f), 9)] {
			n := number(v)
			all += n
			if i != 3 && i != 4 {
				busy += n
			}
		}
	}
	if known && all > c.all && busy >= c.busy {
		m.cpu = float64(busy-c.busy) / float64(all-c.all)
	}
	c.busy, c.all = busy, all

	mem := map[string]uint64{}
	for line := range strings.Lines(c.read("proc/meminfo")) {
		if k, v, ok := strings.Cut(line, ":"); ok {
			mem[k] = number(strings.TrimSuffix(strings.TrimSpace(v), " kB")) << 10
		}
	}
	if t, a := mem["MemTotal"], mem["MemAvailable"]; t > a {
		m.memTotal, m.memUsed = t, t-a
	}

	var fs syscall.Statfs_t
	if err := syscall.Statfs(filepath.Join(c.root, "/"), &fs); err == nil {
		b := uint64(fs.Bsize) //nolint:gosec // a block size
		m.diskTotal, m.diskUsed = fs.Blocks*b, (fs.Blocks-fs.Bavail)*b
	}

	for line := range strings.Lines(c.read("proc/net/dev")) {
		name, rest, ok := strings.Cut(line, ":")
		f := strings.Fields(rest)
		if name = strings.TrimSpace(name); !ok || len(f) < 9 || !physical(c.root, name) {
			continue
		}
		m.rxAll += number(f[0])
		m.txAll += number(f[8])
	}
	if known && m.rxAll >= c.rx && m.txAll >= c.tx {
		m.rx, m.tx = float64(m.rxAll-c.rx)/secs, float64(m.txAll-c.tx)/secs
	}
	c.rx, c.tx = m.rxAll, m.txAll

	for _, pattern := range []string{"sys/class/hwmon/hwmon*/temp*_input", "sys/class/thermal/thermal_zone*/temp"} {
		files, _ := filepath.Glob(filepath.Join(c.root, pattern))
		for _, f := range files {
			b, err := os.ReadFile(f) //nolint:gosec // from the pattern above
			if err != nil {
				continue
			}
			// Sensors that are not connected report nonsense.
			if t := float64(number(string(b))) / 1000; t > m.temp && t < 130 {
				m.temp = t
			}
		}
	}
	return m
}

// physical reports whether a network interface is a real one: containers,
// bridges and tunnels carry the same traffic again.
func physical(root, name string) bool {
	_, err := os.Stat(filepath.Join(root, "sys/class/net", name, "device"))
	return err == nil
}

// visit is one person's time at the computer.
type visit struct {
	User string    `json:"user"`
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

const (
	maxVisits = 20
	// sameVisit is how long someone may be away and still be on the same
	// visit (a quick logout, or a restart of this service).
	sameVisit = 5 * time.Minute
	// saveVisits is how often a visit in progress is saved.
	saveVisits = time.Minute
)

// visitors remembers who used the computer, newest last. systemd no longer
// keeps such a record that can be read without its own libraries.
type visitors struct {
	path  string // "": not saved
	log   *slog.Logger
	list  []visit
	saved time.Time
}

func loadVisitors(path string, log *slog.Logger) *visitors {
	v := &visitors{path: path, log: log}
	if b, err := os.ReadFile(path); err == nil { //nolint:gosec // our own file
		if err := json.Unmarshal(b, &v.list); err != nil {
			log.Warn(fmt.Sprintf("recent users: %v", err))
			v.list = nil
		}
	}
	return v
}

// seen notes that user is logged in at the screen.
func (v *visitors) seen(user string, now time.Time) {
	n := len(v.list)
	if n > 0 && v.list[n-1].User == user && now.Sub(v.list[n-1].To) < sameVisit {
		v.list[n-1].To = now
		if now.Sub(v.saved) < saveVisits && now.After(v.saved) {
			return
		}
	} else {
		v.list = append(v.list, visit{user, now, now})
		if len(v.list) > maxVisits {
			v.list = v.list[1:]
		}
	}
	v.saved = now
	if v.path == "" {
		return
	}
	b, err := json.Marshal(v.list)
	if err == nil {
		if err = os.WriteFile(v.path+".new", b, 0o600); err == nil {
			err = os.Rename(v.path+".new", v.path)
		}
	}
	if err != nil {
		v.log.Warn(fmt.Sprintf("recent users: %v", err))
	}
}
