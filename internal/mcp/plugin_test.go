package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
)

// daemon is a core with the services vpn and api, the network dev and its boxes
// a and b, and the plugin, whose page is at https://x.test.
type daemon struct {
	*Plugin
	t       *testing.T
	api     *http.ServeMux
	objects *objects.Objects
	run     *run.Runner
}

func newDaemon(t *testing.T, devRoutes ...string) *daemon {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	store, err := OpenStore(filepath.Join(dir, "requests.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	rn := &run.Runner{State: filepath.Join(dir, "state"), Dir: filepath.Join(dir, "run")}
	objs := &objects.Objects{
		State: st, Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(...string) error { return nil },
	}
	d := &daemon{t: t, api: http.NewServeMux(), objects: objs, run: rn}
	d.Plugin = New(store, objs, &firewall.Firewall{Objects: objs}, &boxes.Boxes{Objects: objs, Run: rn}, approvers(nil))
	d.Routes(d.api, http.NewServeMux())
	d.put(conf.KindService, "vpn", "Unit=vpn.service", "Exit=wg0")
	d.put(conf.KindService, "api", "Unit=api.service")
	var settings []string
	for _, r := range devRoutes {
		settings = append(settings, "Route="+r)
	}
	d.put(conf.KindNetwork, "dev", settings...)
	d.put(conf.KindBox, "a", "Image=i", "Network=dev")
	d.put(conf.KindBox, "b", "Image=i", "Network=dev")
	return d
}

func (d *daemon) change(c core.Change) {
	d.t.Helper()
	if _, err := d.objects.Apply(c); err != nil {
		d.t.Fatal(err)
	}
}

// put saves an object with settings, each <key>=<value>.
func (d *daemon) put(kind, name string, settings ...string) {
	d.t.Helper()
	o := conf.Object{Kind: kind, Name: name}
	for _, s := range settings {
		k, v, _ := strings.Cut(s, "=")
		o.Settings = append(o.Settings, conf.Setting{Key: k, Value: v})
	}
	d.change(core.Change{Put: []conf.Object{o}})
}

func (d *daemon) addAcme() {
	d.t.Helper()
	d.change(core.Change{AddTenants: []string{"acme"}})
	d.put(conf.KindNetwork, "dev.acme")
	d.put(conf.KindBox, "a.acme", "Image=i", "Network=dev")
}

// routes are those of the network dev.
func (d *daemon) routes() []string {
	d.t.Helper()
	st, err := d.objects.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	out := []string{}
	for _, r := range routesOf(st.Config.Networks["dev"]) {
		out = append(out, r.Name+" "+r.Service)
	}
	return out
}

func (d *daemon) mustAsk(box string, names ...string) api.Request {
	d.t.Helper()
	r, err := d.ask(box, names, "", "need it")
	if err != nil {
		d.t.Fatal(err)
	}
	return r
}

func (d *daemon) call(method, path string, in any) *httptest.ResponseRecorder {
	var body bytes.Buffer
	if in != nil {
		json.NewEncoder(&body).Encode(in)
	}
	w := httptest.NewRecorder()
	d.api.ServeHTTP(w, httptest.NewRequest(method, path, &body))
	return w
}

func (d *daemon) must(method, path string, in, out any) {
	d.t.Helper()
	w := d.call(method, path, in)
	if w.Code != 200 {
		d.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	if out != nil {
		if err := json.NewDecoder(w.Body).Decode(out); err != nil {
			d.t.Fatal(err)
		}
	}
}

// refused calls the API and returns its error.
func (d *daemon) refused(method, path string, in any) string {
	d.t.Helper()
	w := d.call(method, path, in)
	if w.Code == 200 {
		d.t.Errorf("%s %s: accepted", method, path)
	}
	var e api.Error
	json.Unmarshal(w.Body.Bytes(), &e)
	return e.Error
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// busyFirewall has something else change before each of the next changes.
type busyFirewall struct {
	core.Firewall
	first []func()
}

func (f *busyFirewall) Set(version int64, add, remove []core.Rule) error {
	if len(f.first) > 0 {
		fn := f.first[0]
		f.first = f.first[1:]
		fn()
	}
	return f.Firewall.Set(version, add, remove)
}

// An unrelated change during an approval doesn't stop it, but one of the
// network or the box does.
func TestApproveWhileChanging(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*daemon)
		err    string
	}{
		"unrelated":   {change: func(d *daemon) { d.put(conf.KindNetwork, "lab") }},
		"moved":       {change: func(d *daemon) { d.put(conf.KindBox, "a", "Image=i", "Network=lab") }, err: "no longer in network dev"},
		"sealed":      {change: func(d *daemon) { d.put(conf.KindNetwork, "dev") }, err: "sealed"},
		"box removed": {change: func(d *daemon) { d.change(core.Change{Remove: []conf.Key{{Kind: conf.KindBox, Name: "a"}}}) }, err: "no box"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDaemon(t, "known.com service:direct")
			d.put(conf.KindNetwork, "lab", "Route=known.com service:direct")
			r := d.mustAsk("a", "new.com")
			d.firewall = &busyFirewall{d.firewall, []func(){func() { c.change(d) }}}
			_, err := d.decide(r.ID, true, "me")
			routed := slices.Contains(d.routes(), "new.com direct")
			approvals, _ := d.store.approvals()
			if c.err == "" {
				if err != nil || !routed || len(approvals) != 1 {
					t.Errorf("%v, routed %t, approvals %+v", err, routed, approvals)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.err) || routed || len(approvals) != 0 {
				t.Errorf("%v, routed %t, approvals %+v, want %q", err, routed, approvals, c.err)
			}
			got, err := d.store.request(r.ID)
			if name == "box removed" {
				if !errors.Is(err, errNoRequest) {
					t.Errorf("kept %+v, %v", got, err)
				}
			} else if got.Status != api.Pending || got.By != "" || !strings.Contains(got.Note, c.err) {
				t.Errorf("%+v", got)
			}
		})
	}
}

// An approval that was interrupted, such as by a stop of the daemon, is finished.
func TestResume(t *testing.T) {
	d := newDaemon(t, "known.com service:direct")
	unsaved, saved, stale := d.mustAsk("a", "one.com"), d.mustAsk("a", "two.com"), d.mustAsk("b", "three.com")
	revoked := d.mustAsk("a", "four.com", "five.com")
	for _, r := range []api.Request{unsaved, saved, stale, revoked} {
		if err := d.store.startApproval(r, "me"); err != nil {
			t.Fatal(err)
		}
	}
	d.change(core.Change{AddRules: append(rulesOf(saved), rulesOf(revoked)...)})
	if err := d.revoke(map[string]string{"default": "me"}, api.Access{Network: "dev", Service: "direct", Name: "four.com"}); err != nil {
		t.Fatal(err)
	}
	d.put(conf.KindNetwork, "lab", "Route=known.com service:direct")
	d.put(conf.KindBox, "b", "Image=i", "Network=lab")
	if r, _ := d.store.request(saved.ID); r.Status != api.Pending || r.By != "" {
		t.Errorf("before the start: %+v", r)
	}

	// A decision finishes the others first.
	if _, err := d.decide(saved.ID, true, "you"); err == nil || !strings.Contains(err.Error(), "already approved by me") {
		t.Errorf("approved again: %v", err)
	}
	for _, r := range []api.Request{unsaved, saved, revoked} {
		if got, _ := d.store.request(r.ID); got.Status != api.Approved || got.By != "me" {
			t.Errorf("%+v", got)
		}
	}
	if got, _ := d.store.request(stale.ID); got.Status != api.Pending || !strings.Contains(got.Note, "no longer in network dev") {
		t.Errorf("%+v", got)
	}
	if got, want := d.routes(), []string{"known.com direct", "two.com direct", "five.com direct", "one.com direct"}; !slices.Equal(got, want) {
		t.Errorf("routes %q, want %q", got, want)
	}
	if ok, _ := d.store.approvals(); len(ok) != 3 {
		t.Errorf("approvals %+v", ok)
	}
}

// What the plugin has for a route or box goes with it, so a later one
// of that name doesn't get it.
func TestForget(t *testing.T) {
	d := newDaemon(t, "known.com service:direct")
	r := d.mustAsk("a", "a.com", "b.com")
	d.mustAsk("a", "c.com")
	if _, err := d.decide(r.ID, true, "me"); err != nil {
		t.Fatal(err)
	}
	approvals := func() (out []string) {
		all, err := d.store.approvals()
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range all {
			out = append(out, a.Name)
		}
		return out
	}
	// Also if the name then goes to another service.
	for _, service := range []string{"vpn", "direct"} {
		d.put(conf.KindNetwork, "dev", "Route=known.com service:direct", "Route=b.com service:direct", "Route=a.com service:"+service)
		if got := approvals(); !slices.Equal(got, []string{"b.com"}) {
			t.Errorf("approvals %q", got)
		}
	}

	// The requests go with the box, and the approvals stay with the network.
	d.change(core.Change{Remove: []conf.Key{{Kind: conf.KindBox, Name: "a"}}})
	if all, _ := d.store.requests(); len(all) != 0 || len(approvals()) != 1 {
		t.Errorf("requests %+v, approvals %q", all, approvals())
	}

	// So does the approval of a request whose routes were just saved. If they
	// weren't, it goes with the box.
	saved, unsaved := d.mustAsk("b", "saved.com"), d.mustAsk("b", "unsaved.com")
	for _, r := range []api.Request{saved, unsaved} {
		if err := d.store.startApproval(r, "me"); err != nil {
			t.Fatal(err)
		}
	}
	d.change(core.Change{AddRules: rulesOf(saved)})
	d.change(core.Change{Remove: []conf.Key{{Kind: conf.KindBox, Name: "b"}}})
	if got := approvals(); !slices.Equal(got, []string{"b.com", "saved.com"}) {
		t.Errorf("approvals %q", got)
	}
}
