package panel

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/objects"
)

// boxOf are the settings of a box, or nil if there is none.
func boxOf(objs *objects.Objects, box string) []string {
	o, _ := must(objs.Load()).Object(conf.KindBox, box)
	var out []string
	for _, s := range o.Settings {
		out = append(out, s.Key+"="+s.Value)
	}
	return out
}

func TestAddBox(t *testing.T) {
	const ok = `{"tenant":"default","name":"new","settings":{"Image":["i"],"Network":["dev"],"Volume":["/a","/b"]},"env":{"K":"a=b"},"start":true}`
	want := []string{"Image=i", "Network=dev", "Volume=/a", "Volume=/b", "Env=K=a=b"}
	for name, c := range map[string]struct {
		old, new string // in ok
		code     int
	}{
		"ok":                 {"", "", 200},
		"file of the host":   {`["i"]`, `["/etc/shadow"]`, 400},
		"another's network":  {`["dev"]`, `["dev.acme"]`, 400},
		"no such network":    {`["dev"]`, `["nope"]`, 400},
		"no network":         {`,"Network":["dev"]`, ``, 400},
		"unknown setting":    {`"Image"`, `"Device"`, 400},
		"bad variable":       {`"K"`, `"K=x"`, 400},
		"setting in another": {`["i"]`, `["i\nNetwork=x"]`, 400},
		"another's name":     {`"new"`, `"new.acme"`, 400},
		"exists":             {`"new"`, `"web"`, 400},
		"another tenant":     {`"default"`, `"acme"`, 404},
	} {
		t.Run(name, func(t *testing.T) {
			objs, bx, h := testPanel(t, admins{"default"})
			var started []string
			bx.Systemctl = func(args ...string) error { started = append(started, strings.Join(args, " ")); return nil }
			w := post(h, "/boxes", strings.Replace(ok, c.old, c.new, 1))
			if w.Code != c.code {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if c.code != http.StatusOK {
				if got := boxOf(objs, "new"); got != nil || started != nil {
					t.Errorf("%q, %q", got, started)
				}
				return
			}
			if got := boxOf(objs, "new"); !slices.Equal(got, want) {
				t.Errorf("%q", got)
			}
			if !slices.Equal(started, []string{"start --no-block cradle-box@new.service"}) {
				t.Errorf("%q", started)
			}
		})
	}

	// Without an image, it gets the default one.
	objs, _, h := testPanel(t, admins{"default"})
	if w := post(h, "/boxes", `{"tenant":"default","name":"new","settings":{"Network":["dev"]}}`); w.Code != 200 || !slices.Equal(boxOf(objs, "new"), []string{"Network=dev", "Image=" + conf.DefaultImage}) {
		t.Errorf("%d %s: %q", w.Code, w.Body, boxOf(objs, "new"))
	}

	// It is saved even if it can't start.
	objs, bx, h := testPanel(t, admins{"default"})
	bx.Systemctl = func(...string) error { return errors.New("boom") }
	if w := post(h, "/boxes", ok); w.Code != 500 || !slices.Equal(boxOf(objs, "new"), want) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestChangeBox(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	objs, _, h := testPanel(t, admins{"default"})
	must(objs.Apply(core.Change{Put: []conf.Object{{Kind: conf.KindBox, Name: "file", Settings: []conf.Setting{{Key: "Image", Value: "/i.tar"}, {Key: "Network", Value: "dev"}}}}}))
	var answers strings.Builder
	for _, c := range []struct {
		box, body string
		code      int
		want      []string // nil: as before
	}{
		{"web", `{"settings":{"CPU":["2"]}}`, 200, []string{"Image=i", "Network=dev", "Env=KEY=hunter2", "CPU=2"}},
		{"web", `{"env":{"NEW":""}}`, 200, []string{"Image=i", "Network=dev", "Env=KEY=hunter2", "Env=NEW=", "CPU=2"}},
		{"web", `{"settings":{"CPU":[]},"env":{"KEY":"hunter3"}}`, 200, []string{"Image=i", "Network=dev", "Env=KEY=hunter3", "Env=NEW="}},
		{"web", `{"env":{"KEY":"hunter2\nx"}}`, 400, nil},
		{"web", `{"settings":{"Image":["/etc/shadow"]}}`, 400, nil},
		{"web", `{"settings":{"CPU":["0"]}}`, 400, nil},
		{"web", `{"settings":{"Env":["A=b"]}}`, 400, nil},
		{"web", `{"env":{"KEY":null,"NEW":null}}`, 200, []string{"Image=i", "Network=dev"}},
		{"file", `{"settings":{"Image":["/i.tar"],"CPU":["2"]}}`, 200, []string{"Image=/i.tar", "Network=dev", "CPU=2"}},
		{"file", `{"settings":{"Image":["/other.tar"]}}`, 400, nil},
		{"nope", `{}`, 400, nil},
		{"other.acme", `{}`, 404, nil},
	} {
		if c.want == nil {
			c.want = boxOf(objs, c.box)
		}
		w := post(h, "/boxes/"+c.box, c.body)
		if got := boxOf(objs, c.box); w.Code != c.code || !slices.Equal(got, c.want) {
			t.Errorf("%s %s: %d %s: %q", c.box, c.body, w.Code, w.Body, got)
		}
		answers.Write(w.Body.Bytes())
		answers.WriteString(get(h, "/graph").Body.String())
	}
	if s := log.String() + answers.String(); !strings.Contains(s, "box changed") || strings.Contains(s, "hunter") {
		t.Error(s)
	}
}

func TestRemoveBox(t *testing.T) {
	objs, bx, h := testPanel(t, admins{"default"})
	if w := post(h, "/boxes/web/remove", `{}`); w.Code != 400 || !strings.Contains(w.Body.String(), "stop box web first") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	bx.Report("web", api.State{Phase: api.Stopped})
	if w := post(h, "/boxes/other.acme/remove", `{}`); w.Code != 404 || boxOf(objs, "other.acme") == nil {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	var purge []bool
	objs.Observe(core.Observer{Check: func(e *core.Event) error {
		purge = append(purge, e.Purge)
		if e.Purge {
			return errors.New("not in this test") // it needs ZFS
		}
		return nil
	}})
	if w := post(h, "/boxes/web/remove", `{"purge":true}`); w.Code != 500 || boxOf(objs, "web") == nil {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := post(h, "/boxes/web/remove", `{}`); w.Code != http.StatusOK || boxOf(objs, "web") != nil || !slices.Equal(purge, []bool{true, false}) {
		t.Errorf("%d %s: %v", w.Code, w.Body, purge)
	}
}
