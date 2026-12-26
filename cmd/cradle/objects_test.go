package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
)

// fakeDaemon answers the CLI: get has the answers to GETs by path, and every
// other request gets null. It returns those other requests, each as "<method>
// <path> <body>".
func fakeDaemon(t *testing.T, get map[string]string) *[]string {
	t.Helper()
	// t.TempDir contains the test's name, which can be too long for a socket.
	dir, err := os.MkdirTemp("", "cradle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, get[r.URL.String()])
			return
		}
		body, _ := io.ReadAll(r.Body)
		got = append(got, strings.TrimSpace(r.Method+" "+r.URL.String()+" "+string(body)))
		io.WriteString(w, "null")
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	t.Setenv("CRADLE_SOCKET", socket)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CRADLE_TENANT", "acme")
	return &got
}

func TestObjectCommands(t *testing.T) {
	const dev = `[{"kind":"network","name":"dev.acme","settings":[]}]`
	const lab = `[{"kind":"network","name":"dev.acme"},{"kind":"network","name":"lab.acme"}]`
	for _, c := range []struct {
		args, networks string
		want           []string
		err            string
	}{
		{args: "new web --image i --cpu 2 --memory 4G --autostart --env A=1 --env B=2 --start", networks: dev, want: []string{
			`POST /v1/objects/box/web.acme [{"key":"Image","value":"i"},{"key":"Network","value":"dev"},{"key":"CPU","value":"2"},{"key":"Memory","value":"4G"},{"key":"Env","value":"A=1"},{"key":"Env","value":"B=2"},{"key":"Autostart","value":"yes"}]`,
			`POST /v1/boxes/web.acme/start`,
		}},
		{args: "new web --network lab", networks: lab, want: []string{`POST /v1/objects/box/web.acme [{"key":"Network","value":"lab"}]`}},
		{args: "new web", networks: lab, err: "give --network: dev, lab"},
		{args: "new web", networks: "[]", err: "tenant acme has no network"},
		{args: "set web.default --disk 20G --env= --autostart=false", want: []string{`PATCH /v1/objects/box/web {"Autostart":null,"DiskSize":["20G"],"Env":[]}`}},
		{args: "set web", err: "nothing to change"},
		{args: "rm web", want: []string{"DELETE /v1/objects/box/web.acme"}},
		{args: "rm web --purge", want: []string{"DELETE /v1/objects/box/web.acme?purge=yes"}},
		{args: "network set dev --egress enforce", want: []string{`PATCH /v1/objects/network/dev.acme {"Egress":["enforce"]}`}},
		{args: "service new vpn --unit vpn.service --exit wg0", want: []string{
			`POST /v1/objects/service/vpn.acme [{"key":"Unit","value":"vpn.service"},{"key":"Exit","value":"wg0"}]`,
		}},
		{args: "service new api --type inject --upstream https://a.com/v1 --scheme Bearer --value-file /etc/../etc/key", want: []string{
			`POST /v1/objects/service/api.acme [{"key":"Type","value":"inject"},{"key":"Upstream","value":"https://a.com/v1"},{"key":"ValueFile","value":"/etc/key"},{"key":"Scheme","value":"Bearer"}]`,
		}},
		{args: "service set api --value-file secret:key", want: []string{`PATCH /v1/objects/service/api.acme {"ValueFile":["secret:key"]}`}},
		{args: "secret set key testdata/none", err: "no such file"},
		{args: "secret rm key", want: []string{"DELETE /v1/secrets/key.acme"}},
		{args: "service set api --scheme=", want: []string{`PATCH /v1/objects/service/api.acme {"Scheme":[]}`}},
		{args: "service restart api", want: []string{"POST /v1/objects/service/api.acme/restart"}},
		{args: "service new lan --direct --uplink eth0", want: []string{
			`POST /v1/objects/service/lan.acme [{"key":"Kind","value":"direct"},{"key":"Uplink","value":"eth0"}]`,
		}},
		{args: "attach dev direct", want: []string{`PUT /v1/objects/network/dev.acme/routes {"service":"direct"}`}},
		{args: "attach service:vpn direct default --replace", want: []string{
			`PUT /v1/objects/service/vpn.acme/routes {"service":"direct","names":["default"],"replace":true}`,
		}},
		{args: "detach dev vpn a.com b.com", want: []string{"DELETE /v1/objects/network/dev.acme/routes?name=a.com&name=b.com&service=vpn"}},
		{args: "tenant new lab", want: []string{"POST /v1/tenants/lab"}},
		{args: "request approve #3", want: []string{"POST /v1/requests/3/approve"}},
		{args: "request deny 3", want: []string{"POST /v1/requests/3/deny"}},
		{args: "request deny 3/../4", err: "bad request id"},
		{args: "token create web app --expires never --note x", want: []string{`POST /v1/tokens {"note":"x","box":"web.acme","port":"app"}`}},
		{args: "token create --allow approve --expires never", want: []string{`POST /v1/tokens {"action":"approve","tenant":"acme"}`}},
		{args: "token create web --allow approve", err: "not a box"},
		{args: "token create --tenant lab --allow admin --expires never", want: []string{`POST /v1/tokens {"action":"admin","tenant":"lab"}`}},
		{args: "token create web --allow admin", err: "not a box"},
		{args: "token create", err: "give --tenant, or a box"},
		{args: "grant add oidc:alice --tenant lab --endpoint public", want: []string{`POST /v1/grants {"to":"oidc:alice","tenant":"lab","endpoints":["public"]}`}},
		{args: "grant add token:3 web --tenant lab", err: "give --tenant, or a box"},
		{args: "grant rm #3", want: []string{"DELETE /v1/grants/3"}},
		{args: "token rm token:3", want: []string{"DELETE /v1/tokens/3"}},
	} {
		t.Run(c.args, func(t *testing.T) {
			got := fakeDaemon(t, map[string]string{"/v1/objects/network?tenant=acme": c.networks})
			cmd := rootCmd()
			cmd.SetArgs(strings.Fields(c.args))
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Errorf("got %v, want %q", err, c.err)
			}
			if !slices.Equal(*got, c.want) {
				t.Errorf("got  %q\nwant %q", *got, c.want)
			}
		})
	}
}

func TestTypeSettings(t *testing.T) {
	got := typeSettings([]conf.ServiceType{
		{Name: "a", About: "one", Settings: []conf.TypeSetting{{Key: "ValueFile", Usage: "x", Required: true, File: true}}},
		{Name: "b", About: "two", Settings: []conf.TypeSetting{{Key: "ValueFile", Usage: "y", File: true}, {Key: "Port", Usage: "z"}}},
	})
	want := []setting{
		{flag: "type", key: "Type", usage: "run a prefab instead of units: a is one; b is two", oneOf: []string{"a", "b"}},
		{flag: "value-file", key: "ValueFile", usage: "a: x, as secret:<secret> or a file on the host (required); b: y, as secret:<secret> or a file on the host", file: true},
		{flag: "port", key: "Port", usage: "b: z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestCompleteRoute(t *testing.T) {
	fakeDaemon(t, map[string]string{
		"/v1/objects/network": `[{"name":"dev.acme","settings":[{"key":"Route","value":"default service:direct"},{"key":"Route","value":"a.com service:vpn"},{"key":"Route","value":"b.com service:vpn"}]},{"name":"dev"}]`,
		"/v1/objects/service": `[{"name":"vpn.acme"},{"name":"other"}]`,
	})
	for _, c := range []struct {
		existing   bool
		args, want string
	}{
		{false, "", "dev dev.default service:vpn service:other.default"},
		{false, "dev", "direct vpn"},
		{false, "dev.default", "direct other"},
		{true, "dev", "direct vpn"},
		{true, "dev vpn", "a.com b.com"},
		{true, "dev vpn a.com", "b.com"},
	} {
		got, _ := completeRoute(c.existing)(nil, strings.Fields(c.args), "")
		if strings.Join(got, " ") != c.want {
			t.Errorf("existing %t, %q: got %q, want %q", c.existing, c.args, got, c.want)
		}
	}
}
