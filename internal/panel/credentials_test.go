package panel

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

func TestCredentials(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	objs, _, h := testPanel(t, admins{"default"})
	var answers strings.Builder
	for _, c := range []struct {
		path, body string
		code       int
		want       string // each stored one, and whose the box gets
	}{
		{"", `{"tenant":"default","name":"key","value":"hunter2"}`, 200, "key@ | tenant -"},
		{"", `{"tenant":"default","name":"key","value":"hunter2"}`, 400, "key@ | tenant -"}, // there is one
		{"", `{"tenant":"default","name":"key","value":"hunter2\n","replace":true}`, 200, "key@ | tenant -"},
		{"", `{"tenant":"default","box":"web","name":"key","value":"hunter2"}`, 200, "key@ key@web | box -"},
		{"/remove", `{"tenant":"default","name":"key"}`, 200, "key@web | box -"},
		{"/remove", `{"tenant":"default","box":"web","name":"other"}`, 400, "key@web | box -"},
		{"/remove", `{"tenant":"default","box":"web","name":"key"}`, 200, "| - -"},
		{"", `{"tenant":"default","box":"nope","name":"key","value":"hunter2"}`, 400, "| - -"},
		{"", `{"tenant":"default","box":"other.acme","name":"key","value":"hunter2"}`, 400, "| - -"},
		{"/remove", `{"tenant":"default","box":"../..","name":"key"}`, 400, "| - -"},
		{"", `{"tenant":"default","name":"../key","value":"hunter2"}`, 400, "| - -"},
		{"", `{"tenant":"acme","name":"key","value":"hunter2"}`, 404, "| - -"},
		{"", `{"tenant":"acme","box":"other","name":"key","value":"hunter2"}`, 404, "| - -"},
		{"/remove", `{"tenant":"acme","name":"key"}`, 404, "| - -"},
	} {
		w := post(h, "/credentials"+c.path, c.body)
		g := graphOf(t, h, "default")
		var got []string
		for _, cred := range g.Credentials {
			got = append(got, cred.Name+"@"+cred.Box)
		}
		got = append(got, "|")
		i := slices.IndexFunc(g.Nodes, func(n *Node) bool { return n.ID == "box:web" })
		for _, slot := range g.Nodes[i].Credentials {
			if slot.From == "" {
				slot.From = "-"
			}
			got = append(got, slot.From)
		}
		if s := strings.Join(got, " "); w.Code != c.code || s != c.want {
			t.Errorf("%s %s: %d %s: %q", c.path, c.body, w.Code, w.Body, s)
		}
		answers.Write(w.Body.Bytes())
		answers.WriteString(get(h, "/graph").Body.String())
	}
	if s := log.String() + answers.String(); !strings.Contains(s, "credential removed") || strings.Contains(s, "hunter2") {
		t.Error(s)
	}

	// Those of a box without a disk are unknown, and left out.
	must(objs.Apply(core.Change{Put: []conf.Object{{Kind: conf.KindBox, Name: "new", Settings: []conf.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "dev"}}}}}))
	for _, n := range graphOf(t, h, "default").Nodes {
		if want := map[string][]api.CredentialSlot{"box:web": {{Name: "key", About: "<i>a key</i>"}, {Name: "other"}}}[n.ID]; !slices.Equal(n.Credentials, want) || (n.Credentials == nil) != (want == nil) {
			t.Errorf("%s: %v", n.ID, n.Credentials)
		}
	}
}
