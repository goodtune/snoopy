package archive

import (
	"net/url"
	"testing"
	"time"
)

func TestLinksExpire(t *testing.T) {
	l := NewLinks()
	now := time.Unix(1_800_000_000, 0)
	l.now = func() time.Time { return now }
	address, expires := l.Make("", Clip{User: "alex", Start: now.Add(-time.Hour), End: now})
	u, err := url.Parse(address)
	if err != nil || !expires.Equal(now.Add(LinkTime)) {
		t.Fatal(expires, err)
	}
	now = expires.Add(-time.Second)
	if camera, q, err := l.Check(u.Query()); err != nil || camera != "" || q.User != "alex" || q.To.Sub(q.From) != time.Hour {
		t.Errorf("in time: %q %+v %v", camera, q, err)
	}
	now = expires
	if _, _, err := l.Check(u.Query()); err == nil {
		t.Error("too late, but good")
	}
}
