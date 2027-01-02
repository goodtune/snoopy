package archive

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Camera is one of several archives. Its ID and Name come from the network.
type Camera struct {
	ID, Name, Version string
	Online            bool
	// Archive is nil if there is no token for it.
	Archive Archive
}

const (
	// askAtOnce is how many cameras are asked at a time, and askTime how long
	// each may take to answer a list for all.
	askAtOnce = 8
	askTime   = 20 * time.Second
)

const fleetInstructions = "Saved screens of several desktop computers, by time: video of each camera's view of its screen (one new picture a second), and single frames (JPEG), which are saved when the screen has changed, at most every few seconds.\n\n" +
	"\"camera\" is the id or the name of a computer from list_cameras. Without it, the lists are about all of them, and each says how it went: a computer that is switched off is \"offline\", which is normal, and then nothing can be said about it. The other tools need it unless there is only one.\n\n" + rules

type cameraIn struct {
	Camera string `json:"camera,omitempty" jsonschema:"id or name of the computer, from list_cameras"`
}

type (
	fleetSpanIn struct {
		cameraIn
		spanIn
	}
	fleetFramesIn struct {
		cameraIn
		framesIn
	}
	fleetAtIn struct {
		cameraIn
		atIn
	}
	fleetVideoIn struct {
		cameraIn
		videoIn
	}
)

// CameraRef says which camera something is from.
type CameraRef struct {
	Camera string `json:"camera"`
	Name   string `json:"camera_name"`
}

// Statuses of a camera.
const (
	StatusOK      = "ok"
	StatusOffline = "offline"
	StatusNoToken = "no_token"
	StatusError   = "error"
)

type cameraState struct {
	CameraRef
	Status string `json:"status" jsonschema:"ok, offline, no_token (its archive is not open to this server) or error"`
}

type (
	cameraInfo struct {
		cameraState
		Version string `json:"version,omitempty"`
	}
	camerasOut struct {
		Cameras []cameraInfo `json:"cameras"`
	}
	listOf struct {
		cameraState
		Error string `json:"error,omitempty"`
	}
	segmentsOf struct {
		listOf
		// Left out if the camera did not say; empty if there is nothing.
		Segments []Segment  `json:"segments,omitzero"`
		Next     *time.Time `json:"next,omitempty"`
	}
	framesOf struct {
		listOf
		Frames []Frame    `json:"frames,omitzero"`
		Next   *time.Time `json:"next,omitempty"`
	}
	segmentsOut struct {
		Cameras []segmentsOf `json:"cameras"`
	}
	framesOut struct {
		Cameras []framesOf `json:"cameras"`
	}
	frameOut struct {
		CameraRef
		Frame
	}
	classificationOut struct {
		CameraRef
		Classification
	}
	videoOut struct {
		CameraRef
		VideoLink
	}
)

func (c Camera) ref() CameraRef { return CameraRef{c.ID, c.Name} }

func (c Camera) status() string {
	switch {
	case c.Archive == nil:
		return StatusNoToken
	case !c.Online:
		return StatusOffline
	}
	return StatusOK
}

// find returns the cameras that are called name, by ID or else by name.
func find(all []Camera, name string) []Camera {
	var out []Camera
	for _, c := range all {
		if c.ID == name {
			return []Camera{c}
		}
		if strings.EqualFold(c.Name, name) {
			out = append(out, c)
		}
	}
	return out
}

func list(cameras []Camera) string {
	var s []string
	for _, c := range cameras {
		if len(s) == 50 {
			s = append(s, "...")
			break
		}
		s = append(s, c.Name+" ("+c.ID+")")
	}
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// one returns the camera to ask.
func (m *MCP) one(name string) (Camera, error) {
	all := m.Cameras()
	var found []Camera
	if name != "" {
		found = find(all, name)
		if len(found) == 0 {
			return Camera{}, Errorf(http.StatusNotFound, "there is no camera with that id or name; there are: %s", list(all))
		}
	} else {
		for _, c := range all {
			if c.Archive != nil {
				found = append(found, c)
			}
		}
		if len(found) == 0 {
			return Camera{}, Errorf(http.StatusNotFound, "there is no camera whose archive is open to this server")
		}
	}
	if len(found) > 1 {
		return Camera{}, Errorf(http.StatusBadRequest, "say which camera, by its id: %s", list(found))
	}
	c := found[0]
	switch c.status() {
	case StatusNoToken:
		return c, Errorf(http.StatusForbidden, "the archive of %s is not open to this server: it has no token for it", c.Name)
	case StatusOffline:
		return c, offline(c.Name)
	}
	return c, nil
}

func offline(name string) error {
	e := Errorf(http.StatusBadGateway, "%s is offline: it may be switched off or asleep. What it has saved can be asked for when it is back", name)
	e.Offline = true
	return e
}

// Offline reports whether err is that a camera does not answer.
func Offline(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && e.Offline
}

// each asks the cameras with this name, or all, at the same time.
func each[T, Out any](ctx context.Context, m *MCP, name string, ask func(context.Context, Archive) (T, error), out func(listOf, T) Out) ([]Out, error) {
	cameras := m.Cameras()
	if name != "" {
		c, err := m.one(name)
		if err != nil && !Offline(err) {
			return nil, err
		}
		cameras = []Camera{c}
	}
	all := make([]Out, len(cameras))
	busy := make(chan struct{}, askAtOnce)
	var wg sync.WaitGroup
	for i, c := range cameras {
		wg.Go(func() {
			busy <- struct{}{}
			defer func() { <-busy }()
			state := listOf{cameraState: cameraState{c.ref(), c.status()}}
			var found T
			if state.Status == StatusOK {
				ctx, cancel := context.WithTimeout(ctx, askTime)
				defer cancel()
				var err error
				if found, err = ask(ctx, c.Archive); err != nil {
					var none T
					found, state.Status, state.Error = none, StatusError, m.public(ctx, err).Error()
					if Offline(err) {
						state.Status = StatusOffline
					}
				}
			}
			all[i] = out(state, found)
		})
	}
	wg.Wait()
	return all, nil
}

func (m *MCP) fleetServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "snoopy-hub", Title: "Snoopy camera archives", Version: m.Version},
		&mcp.ServerOptions{Instructions: fleetInstructions, Capabilities: &mcp.ServerCapabilities{}})
	addTool(s, m, tool{"list_cameras", "List computers", "List the desktop computers that have a camera, whether each is online, and whether its archive can be asked.", false},
		func(context.Context, struct{}) (camerasOut, []mcp.Content, error) {
			out := camerasOut{Cameras: []cameraInfo{}}
			for _, c := range m.Cameras() {
				out.Cameras = append(out.Cameras, cameraInfo{cameraState{c.ref(), c.status()}, c.Version})
			}
			return out, nil, nil
		})
	addTool(s, m, tools["list_segments"], func(ctx context.Context, in fleetSpanIn) (segmentsOut, []mcp.Content, error) {
		// What is wrong with the question is not wrong with a camera.
		if _, err := NewQuery(in.From, in.To, in.User, MaxList); err != nil {
			return segmentsOut{}, nil, err
		}
		out, err := each(ctx, m, in.Camera, func(ctx context.Context, a Archive) (Segments, error) { return segments(ctx, a, in.spanIn) },
			func(l listOf, s Segments) segmentsOf { return segmentsOf{l, s.Segments, s.Next} })
		return segmentsOut{out}, nil, err
	})
	addTool(s, m, tools["list_frames"], func(ctx context.Context, in fleetFramesIn) (framesOut, []mcp.Content, error) {
		if _, err := NewQuery(in.From, in.To, in.User, MaxList); err != nil {
			return framesOut{}, nil, err
		}
		out, err := each(ctx, m, in.Camera, func(ctx context.Context, a Archive) (Frames, error) { return frames(ctx, a, in.framesIn) },
			func(l listOf, f Frames) framesOf { return framesOf{l, f.Frames, f.Next} })
		return framesOut{out}, nil, err
	})
	addTool(s, m, tools["get_frame"], func(ctx context.Context, in fleetAtIn) (frameOut, []mcp.Content, error) {
		c, err := m.one(in.Camera)
		if err != nil {
			return frameOut{}, nil, err
		}
		f, more, err := frame(ctx, c.Archive, in.atIn)
		return frameOut{c.ref(), f}, more, err
	})
	addTool(s, m, tools["classify_frame"], func(ctx context.Context, in fleetAtIn) (classificationOut, []mcp.Content, error) {
		c, err := m.one(in.Camera)
		if err != nil {
			return classificationOut{}, nil, err
		}
		out, err := classify(ctx, c.Archive, in.atIn)
		return classificationOut{c.ref(), out}, nil, err
	})
	video := tools["get_video"]
	video.description += " How long the span may be is set on each computer: an hour, unless it was changed."
	addTool(s, m, video, func(ctx context.Context, in fleetVideoIn) (videoOut, []mcp.Content, error) {
		c, err := m.one(in.Camera)
		if err != nil {
			return videoOut{}, nil, err
		}
		v, more, err := m.video(ctx, c.Archive, c.ID, in.videoIn)
		return videoOut{c.ref(), v}, more, err
	})
	return s
}
