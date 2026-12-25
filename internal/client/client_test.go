package client

import "testing"

func TestURL(t *testing.T) {
	c := New("/nonexistent")
	for _, tc := range []struct{ ref, want string }{
		{"/v1/boxes", "http://cradle/v1/boxes"},
		{"/v1/boxes?tenant=a&x=1", "http://cradle/v1/boxes?tenant=a&x=1"},
		{"/v1/boxes/a%2Fb/start", "http://cradle/v1/boxes/a%2Fb/start"},
		{"/v1/boxes/../../etc", "http://cradle/etc"},
	} {
		u, err := c.url(tc.ref)
		if err != nil || u.String() != tc.want {
			t.Errorf("%q: got %v, %v; want %q", tc.ref, u, err, tc.want)
		}
	}
	for _, ref := range []string{"http://evil/v1", "//evil/v1"} {
		if u, err := c.url(ref); err == nil {
			t.Errorf("%q: got %v, want error", ref, u)
		}
	}
}

func TestEscaper(t *testing.T) {
	for _, tc := range []struct {
		in, out string
		detach  bool
	}{
		{"ls\r", "ls\r", false},
		{"~.", "", true},
		{"ls\r~.", "ls\r", true},
		{"a~.", "a~.", false}, // not at the start of a line
		{"~~", "~", false},
		{"~x", "~x", false},
		{"ab\x1dcd", "ab", true},
		{"\x03\x04", "\x03\x04", false}, // Ctrl-C and Ctrl-D reach the box
	} {
		e := escaper{lineStart: true}
		out, detach := e.filter([]byte(tc.in))
		if string(out) != tc.out || detach != tc.detach {
			t.Errorf("%q: got %q, %v; want %q, %v", tc.in, out, detach, tc.out, tc.detach)
		}
	}

	// The sequence can arrive split across reads.
	e := escaper{lineStart: true}
	if out, detach := e.filter([]byte("x\r~")); string(out) != "x\r" || detach {
		t.Fatalf("first read: %q, %v", out, detach)
	}
	if _, detach := e.filter([]byte(".")); !detach {
		t.Fatal("split ~. didn't detach")
	}
}
