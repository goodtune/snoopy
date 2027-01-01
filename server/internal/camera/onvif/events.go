package onvif

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	maxSubscriptions = 16
	maxQueued        = 100
	maxPull          = time.Minute
	minLifetime      = 10 * time.Second
	maxLifetime      = time.Hour
	defLifetime      = time.Minute
)

// topics are the two ways cameras commonly report motion; video recorders
// differ in which one they read, so both are sent.
var topics = []struct {
	path   string
	source [][3]string // name, value, type
	item   string
}{
	{
		"RuleEngine/CellMotionDetector/Motion",
		[][3]string{
			{"VideoSourceConfigurationToken", sourceConfigToken, "tt:ReferenceToken"},
			{"VideoAnalyticsConfigurationToken", "video_analytics_config", "tt:ReferenceToken"},
			{"Rule", "MotionDetectorRule", "xs:string"},
		},
		"IsMotion",
	},
	{"VideoSource/MotionAlarm", [][3]string{{"Source", sourceToken, "tt:ReferenceToken"}}, "State"},
}

// subscription is one PullPoint.
type subscription struct {
	id       string
	lifetime time.Duration
	ends     time.Time
	topics   []bool
	queue    []string
	wake     chan struct{} // holds a value when the queue may have grown
}

// eventHub keeps the motion state and the PullPoints that want to know.
type eventHub struct {
	now func() time.Time

	mu     sync.Mutex
	motion bool
	since  time.Time
	subs   []*subscription // oldest first
}

func (h *eventHub) init(now func() time.Time) { h.now, h.since = now, now() }

func (h *eventHub) set(active bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if active == h.motion {
		return
	}
	h.motion, h.since = active, h.now()
	h.sweep()
	for _, s := range h.subs {
		h.enqueue(s, "Changed")
	}
}

// enqueue adds the state of every wanted topic to s (h.mu held).
func (h *eventHub) enqueue(s *subscription, operation string) {
	at := h.since.UTC().Format("2006-01-02T15:04:05.000Z")
	for i, t := range topics {
		if !s.topics[i] {
			continue
		}
		var src strings.Builder
		for _, it := range t.source {
			fmt.Fprintf(&src, `<tt:SimpleItem Name="%s" Value="%s"/>`, it[0], it[1])
		}
		s.queue = append(s.queue, fmt.Sprintf(`<wsnt:NotificationMessage><wsnt:Topic Dialect="%s">tns1:%s</wsnt:Topic>`+
			`<wsnt:Message><tt:Message UtcTime="%s" PropertyOperation="%s"><tt:Source>%s</tt:Source><tt:Data><tt:SimpleItem Name="%s" Value="%t"/></tt:Data></tt:Message></wsnt:Message></wsnt:NotificationMessage>`,
			topicDialect, t.path, at, operation, src.String(), t.item, h.motion))
	}
	if n := len(s.queue) - maxQueued; n > 0 {
		s.queue = s.queue[n:]
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// sweep drops subscriptions that have ended (h.mu held).
func (h *eventHub) sweep() {
	now, keep := h.now(), h.subs[:0]
	for _, s := range h.subs {
		if s.ends.After(now) {
			keep = append(keep, s)
		}
	}
	clear(h.subs[len(keep):])
	h.subs = keep
}

func (h *eventHub) subscribe(lifetime time.Duration, want []bool) *subscription {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweep()
	if len(h.subs) >= maxSubscriptions {
		// A video recorder that restarts leaves its old one behind.
		h.subs = h.subs[1:]
	}
	s := &subscription{id: uuid.NewString(), lifetime: lifetime, ends: h.now().Add(lifetime), topics: want, wake: make(chan struct{}, 1)}
	h.subs = append(h.subs, s)
	h.enqueue(s, "Initialized")
	return s
}

func (h *eventHub) find(id string) (*subscription, error) {
	h.sweep()
	for _, s := range h.subs {
		if s.id == id {
			return s, nil
		}
	}
	return nil, badRequest("no such subscription, or it has ended", "ter:InvalidArgVal")
}

const (
	topicDialect = "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet"
	evAction     = "http://www.onvif.org/ver10/events/wsdl/EventPortType/"
	pullAction   = "http://www.onvif.org/ver10/events/wsdl/PullPointSubscription/"
	mgrAction    = "http://docs.oasis-open.org/wsn/bw-2/SubscriptionManager/"
)

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

func (d *Device) eventCall(c *call, op string) (action, body string, err error) {
	h := &d.events
	switch op {
	case "GetServiceCapabilities":
		return evAction + op + "Response", fmt.Sprintf(`<tev:GetServiceCapabilitiesResponse><tev:Capabilities WSSubscriptionPolicySupport="false" WSPullPointSupport="true" WSPausableSubscriptionManagerInterfaceSupport="false"`+
			` MaxNotificationProducers="0" MaxPullPoints="%d" PersistentNotificationStorage="false"/></tev:GetServiceCapabilitiesResponse>`, maxSubscriptions), nil
	case "GetEventProperties":
		return evAction + op + "Response", eventProperties(), nil
	case "CreatePullPointSubscription":
		s := h.subscribe(d.lifetime(c.op.text("InitialTerminationTime"), defLifetime), wanted(c.op.text("Filter", "TopicExpression")))
		now := h.now()
		return evAction + op + "Response", "<tev:CreatePullPointSubscriptionResponse><tev:SubscriptionReference>" +
			elem("wsa:Address", d.url(c, subPath+s.id)) + "</tev:SubscriptionReference>" +
			elem("wsnt:CurrentTime", iso(now)) + elem("wsnt:TerminationTime", iso(now.Add(s.lifetime))) + "</tev:CreatePullPointSubscriptionResponse>", nil
	}

	id := strings.TrimPrefix(c.req.URL.Path, subPath)
	switch op {
	case "PullMessages":
		body, err = d.pull(c, id)
		return pullAction + op + "Response", body, err
	case "SetSynchronizationPoint":
		h.mu.Lock()
		defer h.mu.Unlock()
		s, err := h.find(id)
		if err != nil {
			return "", "", err
		}
		h.enqueue(s, "Initialized")
		return pullAction + op + "Response", "<tev:SetSynchronizationPointResponse/>", nil
	case "Renew":
		h.mu.Lock()
		defer h.mu.Unlock()
		s, err := h.find(id)
		if err != nil {
			return "", "", err
		}
		s.lifetime = d.lifetime(c.op.text("TerminationTime"), s.lifetime)
		s.ends = h.now().Add(s.lifetime)
		return mgrAction + op + "Response", "<wsnt:RenewResponse>" + elem("wsnt:TerminationTime", iso(s.ends)) + elem("wsnt:CurrentTime", iso(h.now())) + "</wsnt:RenewResponse>", nil
	case "Unsubscribe":
		h.mu.Lock()
		defer h.mu.Unlock()
		s, err := h.find(id)
		if err != nil {
			return "", "", err
		}
		s.ends = h.now()
		h.sweep()
		return mgrAction + op + "Response", "<wsnt:UnsubscribeResponse/>", nil
	}
	return "", "", unsupported(op)
}

// pull answers PullMessages: at once if something is queued, otherwise when
// something is or the client's timeout passes.
func (d *Device) pull(c *call, id string) (string, error) {
	h := &d.events
	timeout, _ := parseDuration(c.op.text("Timeout"))
	timeout = min(max(timeout, 0), maxPull)
	limit, err := strconv.Atoi(c.op.text("MessageLimit"))
	if err != nil || limit < 1 {
		limit = 1
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for expired := false; ; {
		h.mu.Lock()
		s, err := h.find(id)
		if err != nil {
			h.mu.Unlock()
			return "", err
		}
		// Asking keeps the subscription alive, also while waiting.
		if e := h.now().Add(max(s.lifetime, timeout+minLifetime)); e.After(s.ends) {
			s.ends = e
		}
		if len(s.queue) > 0 || expired {
			n := min(limit, len(s.queue))
			msgs := strings.Join(s.queue[:n], "")
			s.queue = s.queue[n:]
			body := "<tev:PullMessagesResponse>" + elem("tev:CurrentTime", iso(h.now())) + elem("tev:TerminationTime", iso(s.ends)) + msgs + "</tev:PullMessagesResponse>"
			h.mu.Unlock()
			return body, nil
		}
		h.mu.Unlock()
		select {
		case <-s.wake:
		case <-deadline.C:
			expired = true
		case <-c.req.Context().Done():
			return "", c.req.Context().Err()
		}
	}
}

func eventProperties() string {
	var set strings.Builder
	for _, t := range topics {
		var src strings.Builder
		for _, it := range t.source {
			fmt.Fprintf(&src, `<tt:SimpleItemDescription Name="%s" Type="%s"/>`, it[0], it[2])
		}
		parts := strings.Split(t.path, "/")
		root, leaf := parts[0], parts[len(parts)-1]
		open, end := "", ""
		for _, p := range parts[1 : len(parts)-1] {
			open, end = open+"<"+p+">", "</"+p+">"+end
		}
		fmt.Fprintf(&set, `<tns1:%s>%s<%s wstop:topic="true"><tt:MessageDescription IsProperty="true"><tt:Source>%s</tt:Source>`+
			`<tt:Data><tt:SimpleItemDescription Name="%s" Type="xs:boolean"/></tt:Data></tt:MessageDescription></%s>%s</tns1:%s>`,
			root, open, leaf, src.String(), t.item, leaf, end, root)
	}
	return "<tev:GetEventPropertiesResponse><tev:TopicNamespaceLocation>http://www.onvif.org/onvif/ver10/topics/topicns.xml</tev:TopicNamespaceLocation>" +
		"<wsnt:FixedTopicSet>true</wsnt:FixedTopicSet><wstop:TopicSet>" + set.String() + "</wstop:TopicSet>" +
		elem("wsnt:TopicExpressionDialect", topicDialect) +
		elem("wsnt:TopicExpressionDialect", "http://docs.oasis-open.org/wsn/t-1/TopicExpression/Concrete") +
		elem("tev:MessageContentFilterDialect", "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter") +
		elem("tev:MessageContentSchemaLocation", "http://www.onvif.org/onvif/ver10/schema/onvif.xsd") + "</tev:GetEventPropertiesResponse>"
}

// wanted says which topics a filter such as
// "tns1:RuleEngine//.|tns1:VideoSource/MotionAlarm" selects; none means all.
func wanted(filter string) []bool {
	out := make([]bool, len(topics))
	any := false
	for _, f := range strings.Split(filter, "|") {
		f = strings.TrimSuffix(strings.TrimSpace(f), "//.")
		var parts []string
		for _, p := range strings.Split(f, "/") {
			if _, local, ok := strings.Cut(p, ":"); ok {
				p = local
			}
			if p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) == 0 {
			continue
		}
		any = true
		prefix := strings.Join(parts, "/")
		for i, t := range topics {
			if t.path == prefix || strings.HasPrefix(t.path, prefix+"/") {
				out[i] = true
			}
		}
	}
	if !any {
		for i := range out {
			out[i] = true
		}
	}
	return out
}

// lifetime reads a termination time, relative (PT60S) or absolute.
func (d *Device) lifetime(s string, def time.Duration) time.Duration {
	l, ok := parseDuration(s)
	if !ok {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			l, ok = t.Sub(d.now()), true
		}
	}
	if !ok {
		l = def
	}
	return min(max(l, minLifetime), maxLifetime)
}

var durationRE = regexp.MustCompile(`^P(?:(\d{1,4})D)?(?:T(?:(\d{1,6})H)?(?:(\d{1,6})M)?(?:(\d{1,8}(?:\.\d{1,9})?)S)?)?$`)

// parseDuration reads an xs:duration without years and months.
func parseDuration(s string) (time.Duration, bool) {
	m := durationRE.FindStringSubmatch(s)
	if m == nil || s == "P" || strings.HasSuffix(s, "T") {
		return 0, false
	}
	var sec float64
	for i, unit := range []float64{86400, 3600, 60, 1} {
		if m[i+1] != "" {
			v, _ := strconv.ParseFloat(m[i+1], 64)
			sec += v * unit
		}
	}
	return time.Duration(sec * float64(time.Second)), true
}
