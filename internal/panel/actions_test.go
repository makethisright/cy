package panel

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/objects"
)

func post(h http.Handler, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", Path+path, strings.NewReader(body)))
	return w
}

func routesOf(t *testing.T, objs *objects.Objects, kind, name string) []string {
	t.Helper()
	return must(must(objs.Load()).Object(kind, name)).Get("Route")
}

func TestRoutes(t *testing.T) {
	const (
		def = "default service:vpn"
		api = "api.cyac.internal service:api"
		b   = "b.com service:api"
	)
	for name, c := range map[string]struct {
		body string
		code int
		want []string
	}{
		"add":            {`{"from":"network:dev","changes":[{"name":"New.com.","to":"vpn"},{"name":"c.com","to":"direct"}]}`, 200, []string{def, api, b, "new.com service:vpn", "c.com service:direct"}},
		"move":           {`{"from":"network:dev","changes":[{"name":"b.com","was":"api","to":"vpn"}]}`, 200, []string{def, api, "b.com service:vpn"}},
		"move default":   {`{"from":"network:dev","changes":[{"name":"default","was":"vpn","to":"direct"}]}`, 200, []string{api, b, "default service:direct"}},
		"remove":         {`{"from":"network:dev","changes":[{"name":"b.com","was":"api"},{"name":"api.cyac.internal","was":"api"}]}`, 200, []string{def}},
		"of a service":   {`{"from":"service:api","changes":[{"name":"up.com","to":"direct"}]}`, 200, []string{def, api, b}},
		"was elsewhere":  {`{"from":"network:dev","changes":[{"name":"new.com","to":"vpn"},{"name":"b.com","was":"vpn","to":"direct"}]}`, 409, nil},
		"was nowhere":    {`{"from":"network:dev","changes":[{"name":"b.com","to":"vpn"}]}`, 409, nil},
		"is gone":        {`{"from":"network:dev","changes":[{"name":"gone.com","was":"api"}]}`, 409, nil},
		"no name":        {`{"from":"network:dev","changes":[]}`, 400, nil},
		"default again":  {`{"from":"network:dev","changes":[{"name":"Default.","to":"direct"}]}`, 409, nil},
		"twice":          {`{"from":"network:dev","changes":[{"name":"b.com","was":"api"},{"name":"B.com","was":"api","to":"vpn"}]}`, 400, nil},
		"no change":      {`{"from":"network:dev","changes":[{"name":"new.com"}]}`, 400, nil},
		"bad name":       {`{"from":"network:dev","changes":[{"name":"a b","to":"vpn"}]}`, 400, nil},
		"no service":     {`{"from":"network:dev","changes":[{"name":"new.com","to":"nope"}]}`, 400, nil},
		"other tenant's": {`{"from":"network:dev","changes":[{"name":"new.com","to":"vpn.acme"}]}`, 400, nil},
		"a port":         {`{"from":"endpoint:local","changes":[{"name":"app","to":"vpn"}]}`, 400, nil},
		"other tenant":   {`{"from":"network:dev.acme","changes":[{"name":"new.com","to":"direct"}]}`, 404, nil},
	} {
		t.Run(name, func(t *testing.T) {
			objs, _, h := testPanel(t, admins{"default"})
			if w := post(h, "/routes", c.body); w.Code != c.code {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if c.want == nil {
				c.want = []string{def, api, b}
			}
			if got := routesOf(t, objs, conf.KindNetwork, "dev"); !slices.Equal(got, c.want) {
				t.Errorf("%q", got)
			}
		})
	}
}

// A change that the host doesn't follow is saved.
func TestRoutesNotApplied(t *testing.T) {
	objs, _, h := testPanel(t, admins{"default"})
	objs.Observe(core.Observer{Changed: func(*core.Event) error { return errors.New("boom") }})
	w := post(h, "/routes", `{"from":"network:dev","changes":[{"name":"b.com","was":"api"}]}`)
	if w.Code != 500 || !strings.Contains(w.Body.String(), "saved, but not applied") || len(routesOf(t, objs, conf.KindNetwork, "dev")) != 2 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestRestarts(t *testing.T) {
	for path, want := range map[string]string{
		"/boxes/web/start":              "start --no-block cradle-box@web.service",
		"/boxes/web/stop":               "stop --no-block cradle-box@web.service",
		"/boxes/web/restart":            "restart --no-block cradle-box@web.service",
		"/services/vpn/restart":         "restart --no-block wg.service",
		"/boxes/web/reseed":             "404",
		"/boxes/other.acme/stop":        "404",
		"/services/direct.acme/restart": "404",
		"/boxes/nope/stop":              "400",
		"/services/direct/restart":      "400",
	} {
		objs, bx, h := testPanel(t, admins{"default"})
		var got string
		run := func(args ...string) error { got = strings.Join(args, " "); return nil }
		objs.Systemctl, bx.Systemctl = run, run
		w := post(h, path, "")
		if w.Code != http.StatusOK {
			got += strconv.Itoa(w.Code)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}
