package dns

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/lease"
)

// routerServer serves the default tenant's router, next to a tenant whose
// names must not show up. answer is what every upstream says to a query
// for an address, by exit source and name.
type routerServer struct {
	*Server
	zone    Zone
	answers map[string]string // "<exit> <name>" -> address; missing fails
	asked   []string          // "<exit> <name> <type>"
	mapped  []string          // "<virtual IP> <address>"
	mapErr  error
}

func newRouterServer(t *testing.T) *routerServer {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"default/dev.cynetwork": "[Network]\nRoute=nanogpt.cyac.internal service:nanogpt\nRoute=api.example.com service:nanogpt\n" +
			"Route=github.com service:mullvad\nRoute=default service:direct\n",
		"default/ci.cynetwork":      "[Network]\nRoute=github.com service:direct\n",
		"default/lab.cynetwork":     "[Network]\n",
		"default/nanogpt.cyservice": "[Service]\nUnit=nanogpt.service\nRoute=default service:mullvad\n",
		"default/mullvad.cyservice": "[Service]\nUnit=mullvad.service\nExit=wg0\nDNS=10.64.0.1\nRoute=default service:direct\n",
		"default/a.cybox":           "[Box]\nNetwork=dev\n",
		"default/b.cybox":           "[Box]\nNetwork=ci\n",
		"acme/web.cynetwork":        "[Network]\nRoute=secret.com service:direct\n",
	} {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c, probs, err := conf.LoadRoutes(dir)
	if err != nil || len(probs) > 0 {
		t.Fatal(err, probs)
	}
	if err := lease.Assign(t.TempDir(), c, func(string, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	r := &routerServer{zone: RouterZone(c, "default"), answers: map[string]string{}}
	data, err := json.Marshal(r.zone)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "zone.json")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	r.Server = &Server{File: file, Forward: r.upstream, Map: func(vip, addr netip.Addr) error {
		r.mapped = append(r.mapped, vip.String()+" "+addr.String())
		return r.mapErr
	}}
	return r
}

func (r *routerServer) upstream(_ context.Context, exit Exit, query []byte) ([]byte, error) {
	var p dnsmessage.Parser
	h, _ := p.Start(query)
	q, _ := p.Question()
	name := "?"
	for n, e := range r.zone.Exits {
		if e.Source == exit.Source && slices.Equal(e.Upstreams, exit.Upstreams) {
			name = n
		}
	}
	r.asked = append(r.asked, name+" "+q.Name.String()+" "+q.Type.String())
	a, ok := r.answers[name+" "+q.Name.String()]
	if !ok {
		return nil, errors.New("down")
	}
	if a == "NXDOMAIN" {
		return reply(h, &q, dnsmessage.RCodeNameError, nil), nil
	}
	addr := netip.MustParseAddr(a)
	return reply(h, &q, dnsmessage.RCodeSuccess, &addr), nil
}

var (
	ciBox   = netip.MustParseAddr("10.42.0.3") // networks are leased in name order
	devBox  = netip.MustParseAddr("10.42.1.3")
	labBox  = netip.MustParseAddr("10.42.2.3")
	acmeBox = netip.MustParseAddr("10.42.3.3")
)

func TestRouterZone(t *testing.T) {
	r := newRouterServer(t)
	var from []string
	for _, cl := range r.zone.Clients {
		from = append(from, cl.From.String())
	}
	if want := []string{"10.42.0.0/24", "10.42.1.0/24", "10.42.255.1/32", "10.42.255.3/32"}; !slices.Equal(from, want) {
		t.Errorf("clients = %v, want %v", from, want)
	}
	if e := r.zone.Exits["mullvad"]; len(r.zone.Exits) != 2 || e.Source.String() != "10.42.255.0" || !slices.Equal(e.Upstreams, []string{"10.64.0.1"}) {
		t.Errorf("exits = %+v", r.zone.Exits)
	}
	if e := r.zone.Exits["direct"]; !slices.Equal(e.Upstreams, DefaultUpstreams) {
		t.Errorf("direct = %+v", e)
	}
	names := r.zone.Clients[1].Names
	if r.zone.Maps(names["nanogpt.cyac.internal."]) || !r.zone.Maps(r.zone.Clients[1].Mapped["github.com."].VIP) {
		t.Error("only names routed to an exit may be mapped")
	}
}

func TestRouterAnswers(t *testing.T) {
	r := newRouterServer(t)
	r.answers = map[string]string{
		"mullvad github.com.": "140.82.0.1",
		"direct github.com.":  "140.82.0.2",
		"direct example.com.": "192.0.2.1",
		"mullvad other.com.":  "192.0.2.2",
	}
	dev, ci := r.zone.Clients[1], r.zone.Clients[0]
	injector := netip.MustParseAddr("10.42.255.3")
	for _, tc := range []struct {
		from  netip.Addr
		name  string
		typ   dnsmessage.Type
		rcode dnsmessage.RCode
		addr  netip.Addr
		asked string
	}{
		{devBox, "nanogpt.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, dev.Names["nanogpt.cyac.internal."], ""},
		{devBox, "API.example.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, dev.Names["api.example.com."], ""},
		{devBox, "api.example.com.", typeHTTPS, dnsmessage.RCodeSuccess, netip.Addr{}, ""},
		{devBox, "GitHub.com.", dnsmessage.TypeA, dnsmessage.RCodeServerFailure, netip.Addr{}, "mullvad GitHub.com. TypeA"},
		{devBox, "github.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, dev.Mapped["github.com."].VIP, "mullvad github.com. TypeA"},
		{devBox, "github.com.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, netip.Addr{}, ""},
		{devBox, "github.com.", typeHTTPS, dnsmessage.RCodeSuccess, netip.Addr{}, ""},
		{devBox, "github.com.", typeSVCB, dnsmessage.RCodeSuccess, netip.Addr{}, ""},
		{devBox, "github.com.", dnsmessage.TypeALL, dnsmessage.RCodeSuccess, netip.Addr{}, ""},
		{ciBox, "github.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, ci.Mapped["github.com."].VIP, "direct github.com. TypeA"},
		{devBox, "a.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, devBox, ""},
		{devBox, "b.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeNameError, netip.Addr{}, ""},
		{devBox, "example.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, netip.MustParseAddr("192.0.2.1"), "direct example.com. TypeA"},
		{ciBox, "example.com.", dnsmessage.TypeA, dnsmessage.RCodeRefused, netip.Addr{}, ""},
		{ciBox, "nanogpt.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeNameError, netip.Addr{}, ""},
		{injector, "other.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, netip.MustParseAddr("192.0.2.2"), "mullvad other.com. TypeA"},
		{injector, "nanogpt.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeNameError, netip.Addr{}, ""},
		{labBox, "example.com.", dnsmessage.TypeA, dnsmessage.RCodeRefused, netip.Addr{}, ""},
		{acmeBox, "secret.com.", dnsmessage.TypeA, dnsmessage.RCodeRefused, netip.Addr{}, ""},
	} {
		r.asked = nil
		rcode, addrs := parse(t, r.Answer(t.Context(), tc.from, query(t, tc.name, tc.typ)))
		var want []netip.Addr
		if tc.addr.IsValid() {
			want = []netip.Addr{tc.addr}
		}
		if rcode != tc.rcode || !slices.Equal(addrs, want) {
			t.Errorf("%v %s %v: %v %v, want %v %v", tc.from, tc.name, tc.typ, rcode, addrs, tc.rcode, want)
		}
		var asked []string
		if tc.asked != "" {
			asked = []string{tc.asked}
		}
		if !slices.Equal(r.asked, asked) {
			t.Errorf("%v %s %v asked %v, want %v", tc.from, tc.name, tc.typ, r.asked, asked)
		}
	}
	want := []string{
		dev.Mapped["github.com."].VIP.String() + " 140.82.0.1",
		ci.Mapped["github.com."].VIP.String() + " 140.82.0.2",
	}
	if !slices.Equal(r.mapped, want) {
		t.Errorf("mapped %v, want %v", r.mapped, want)
	}
}

// A virtual IP is only handed out once it leads somewhere public.
func TestMappedFailures(t *testing.T) {
	const name = "mullvad github.com."
	ask := func(r *routerServer) (dnsmessage.RCode, []netip.Addr) {
		return parse(t, r.Answer(t.Context(), devBox, query(t, "github.com.", dnsmessage.TypeA)))
	}
	for _, addr := range []string{"10.0.0.1", "169.254.169.254", "198.18.0.9", "127.0.0.1"} {
		r := newRouterServer(t)
		r.answers[name] = addr
		if rcode, addrs := ask(r); rcode != dnsmessage.RCodeServerFailure || addrs != nil || r.mapped != nil {
			t.Errorf("%s: %v %v, mapped %v", addr, rcode, addrs, r.mapped)
		}
	}

	r := newRouterServer(t)
	r.answers[name] = "NXDOMAIN"
	if rcode, _ := ask(r); rcode != dnsmessage.RCodeNameError {
		t.Errorf("NXDOMAIN became %v", rcode)
	}

	// The helper fails: no answer, and the next query tries again.
	r = newRouterServer(t)
	r.answers[name], r.mapErr = "140.82.0.1", errors.New("down")
	if rcode, _ := ask(r); rcode != dnsmessage.RCodeServerFailure {
		t.Errorf("answered %v without a mapping", rcode)
	}
	r.mapErr = nil
	if rcode, _ := ask(r); rcode != dnsmessage.RCodeSuccess {
		t.Errorf("no recovery: %v", rcode)
	}
	ask(r)
	if len(r.mapped) != 2 || len(r.asked) != 1 {
		t.Errorf("mapped %v, asked %v", r.mapped, r.asked)
	}
}
