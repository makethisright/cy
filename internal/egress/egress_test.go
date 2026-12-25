package egress

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/makethisright/cradle/internal/dns"
)

type fakeSets struct {
	allowed []string
	err     error
	found   map[string]map[Destination]time.Time
}

func (f *fakeSets) Allow(table string, addrs []netip.Addr) error {
	f.allowed = append(f.allowed, fmt.Sprint(table, " ", addrs))
	return f.err
}

func (f *fakeSets) Unresolved(table string) (map[Destination]time.Time, error) {
	if m, ok := f.found[table]; ok {
		return m, nil
	}
	return nil, fs.ErrNotExist
}

var (
	web = netip.MustParseAddr("10.44.1.3")
	ci  = netip.MustParseAddr("10.44.1.4")
)

func newHelper(t *testing.T) (*Helper, *fakeSets) {
	t.Helper()
	data, err := json.Marshal(dns.Zone{Clients: []dns.Client{
		{From: netip.MustParsePrefix("10.44.1.0/24"), Egress: "audit", Names: map[string]netip.Addr{
			"web.cyac.internal.": web, "ci.cyac.internal.": ci,
			"api.cyac.internal.": netip.MustParseAddr("198.18.0.1"),
		}},
		{From: netip.MustParsePrefix("10.44.255.1/32")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sets := &fakeSets{found: map[string]map[Destination]time.Time{}}
	h := &Helper{File: filepath.Join(dir, "zone.json"), Tenant: "acme", Sets: sets, Log: &Log{Dir: dir}}
	if err := os.WriteFile(h.File, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return h, sets
}

func lookup(t *testing.T, h *Helper, from netip.Addr, name string, addrs ...string) error {
	t.Helper()
	l := dns.Lookup{From: from, Name: name, Type: "A", Addresses: []netip.Addr{}}
	for _, a := range addrs {
		l.Addresses = append(l.Addresses, netip.MustParseAddr(a))
	}
	request, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	return h.Handle(string(request))
}

func records(t *testing.T, h *Helper, box string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.Log.Dir, box+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestHandle(t *testing.T) {
	h, sets := newHelper(t)
	for _, addrs := range [][]string{{"1.0.0.1", "10.0.0.1", "1.0.0.1", "1.0.0.2"}, {"192.168.1.1"}, nil} {
		if err := lookup(t, h, web, "example.com.", addrs...); err != nil {
			t.Error(err)
		}
	}
	if want := []string{"cradle-box-web.acme [1.0.0.1 1.0.0.2]"}; !slices.Equal(sets.allowed, want) {
		t.Errorf("allowed %q, want %q", sets.allowed, want)
	}
	if got := records(t, h, "web"); len(got) != 3 || !strings.Contains(got[0], `"name":"example.com.","type":"A","addresses":["1.0.0.1","10.0.0.1"`) {
		t.Errorf("recorded %q", got)
	}
	for _, from := range []string{"10.44.1.5", "198.18.0.1", "10.44.255.1"} {
		if err := lookup(t, h, netip.MustParseAddr(from), "example.com.", "1.0.0.1"); err == nil {
			t.Errorf("a lookup of %s, which is not a box, was accepted", from)
		}
	}
}

// A failed write is slow, so one box must not cause many.
func TestAllowFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, sets := newHelper(t)
		sets.err = errors.New("full")
		for range 3 {
			if err := lookup(t, h, web, "example.com.", "1.0.0.1"); err == nil {
				t.Error("no error")
			}
		}
		if len(sets.allowed) != 1 {
			t.Errorf("%d writes, want 1", len(sets.allowed))
		}
		if got := records(t, h, "web"); len(got) != 1 {
			t.Errorf("recorded %q, want the lookup", got)
		}
		sets.err = nil
		if err := lookup(t, h, ci, "example.com.", "1.0.0.1"); err != nil {
			t.Errorf("the other box: %v", err)
		}
		time.Sleep(time.Second)
		if err := lookup(t, h, web, "example.com.", "1.0.0.1"); err != nil {
			t.Error(err)
		}
	})
}

func TestCollect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, sets := newHelper(t)
		first := time.Now()
		https := Destination{netip.MustParseAddr("1.0.0.1"), "tcp", 443}
		ping := Destination{netip.MustParseAddr("1.0.0.1"), "icmp", 0}
		found := map[Destination]time.Time{https: first}
		sets.found["cradle-box-web.acme"] = found
		h.collect()
		found = map[Destination]time.Time{https: first.Add(3 * time.Millisecond), ping: first}
		sets.found["cradle-box-web.acme"] = found
		h.collect()
		sets.found["cradle-box-web.acme"] = map[Destination]time.Time{https: first.Add(2 * time.Hour)}
		h.collect()

		want := []string{
			`{"time":"2000-01-01T00:00:00Z","address":"1.0.0.1","protocol":"tcp","port":443}`,
			`{"time":"2000-01-01T00:00:00Z","address":"1.0.0.1","protocol":"icmp"}`,
			`{"time":"2000-01-01T02:00:00Z","address":"1.0.0.1","protocol":"tcp","port":443}`,
		}
		if got := records(t, h, "web"); !slices.Equal(got, want) {
			t.Errorf("recorded %q, want %q", got, want)
		}
	})
}

// A box that looks up as many names as it can must not push its other
// records out, or use up another box's budget.
func TestLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newHelper(t)
		if err := h.Log.unresolved("web", Destination{netip.MustParseAddr("1.0.0.1"), "tcp", 443}, time.Now()); err != nil {
			t.Fatal(err)
		}
		const n = 20000
		for i := range n {
			if err := lookup(t, h, web, fmt.Sprintf("n%d.example.com.", i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := lookup(t, h, ci, "example.com."); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if err := lookup(t, h, web, "last.example.com."); err != nil {
			t.Fatal(err)
		}

		got := records(t, h, "web")
		size := len(strings.Join(got, "\n"))
		if !strings.Contains(got[0], `"port":443`) || size > lookupBurst+2*60*lookupRate {
			t.Errorf("%d bytes, first record %s", size, got[0])
		}
		if want := fmt.Sprintf(`"missed":%d`, n-(len(got)-2)); !strings.Contains(got[len(got)-1], want) {
			t.Errorf("last record %s, want %s", got[len(got)-1], want)
		}
		if got := records(t, h, "ci"); len(got) != 1 {
			t.Errorf("the other box has %q", got)
		}
	})
}

func TestRepeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newHelper(t)
		for _, wait := range []time.Duration{0, 59 * time.Minute, 2 * time.Minute} {
			time.Sleep(wait)
			if err := lookup(t, h, web, "example.com.", "1.0.0.1"); err != nil {
				t.Fatal(err)
			}
		}
		if got := records(t, h, "web"); len(got) != 2 {
			t.Errorf("recorded %q, want 2 records", got)
		}
	})
}

func TestRotate(t *testing.T) {
	l := &Log{Dir: t.TempDir()}
	path := filepath.Join(l.Dir, "web.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxFile-5); err != nil {
		t.Fatal(err)
	}
	if err := l.write("web", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := l.write("web", []byte("[]    ")); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "[]    \n" {
		t.Errorf("got %q, %v", data, err)
	}
	if info, err := os.Stat(path + ".1"); err != nil || info.Size() != maxFile-2 {
		t.Errorf("previous file: %v, %v", info, err)
	}
}
