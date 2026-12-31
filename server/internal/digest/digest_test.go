package digest

import "testing"

// The example of RFC 7616, section 3.9.1.
func TestResponse(t *testing.T) {
	got := Response("Mufasa", "http-auth@example.org", "Circle of Life", "GET", "/dir/index.html",
		"7ypf/xlj9XXwfDPEoM4URrv/xwf94BcCAzFZH4GiTo0v", "00000001", "f2/wE4q74E6zIJEtWaHKaf5wv/H5QzzpXusqGemxURZJ")
	if want := "8ca523f5e9506fed4657c9700eebdbec"; got != want {
		t.Errorf("Response = %s, want %s", got, want)
	}
}

func TestParams(t *testing.T) {
	p := Params(`username="a, b", qop=auth, NC=00000001,uri="/x?y=1" , junk`)
	if p["username"] != "a, b" || p["qop"] != "auth" || p["nc"] != "00000001" || p["uri"] != "/x?y=1" || len(p) != 4 {
		t.Errorf("Params = %v", p)
	}
}
