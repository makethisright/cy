package dns

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/lease"
)

func loadConf(t *testing.T, files map[string]string) *conf.Config {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c, probs, err := conf.Load(dir)
	if err != nil || len(probs) > 0 {
		t.Fatal(err, probs)
	}
	if err := lease.Assign(t.TempDir(), c, func(string, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	return c
}

func server(t *testing.T, fwd Forward) *Server {
	t.Helper()
	c := loadConf(t, map[string]string{
		"default/out.cygateway":    "[Gateway]\nKind=direct\nDNS=9.9.9.9\n",
		"default/dev.cynetwork":    "[Network]\nAttach=service:proxy\nAttach=gateway:out\n",
		"default/lab.cynetwork":    "[Network]\nAttach=gateway:out\n",
		"default/sealed.cynetwork": "[Network]\n",
		"default/proxy.cyservice":  "[Service]\nImage=i\nGateway=out\n",
		"default/a.cybox":          "[Box]\nImage=i\nNetwork=dev\n",
		"default/b.cybox":          "[Box]\nImage=i\nNetwork=lab\n",
		"default/c.cybox":          "[Box]\nImage=i\nNetwork=sealed\n",
	})
	zones := t.TempDir()
	if err := Write(c, zones); err != nil {
		t.Fatal(err)
	}
	return &Server{File: Path(zones, "out"), Forward: fwd}
}

var (
	boxA  = netip.MustParseAddr("10.42.0.4")
	boxB  = netip.MustParseAddr("10.42.1.3")
	boxC  = netip.MustParseAddr("10.42.2.3")
	proxy = netip.MustParseAddr("10.42.255.1")
	other = netip.MustParseAddr("10.42.9.10")
)

func query(t *testing.T, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 7, RecursionDesired: true})
	b.StartQuestions()
	b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET})
	msg, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func fakeAnswer(q []byte, truncate bool) []byte {
	var p dnsmessage.Parser
	h, _ := p.Start(q)
	qq, _ := p.Question()
	if truncate {
		ans := reply(h, &qq, dnsmessage.RCodeSuccess, nil)
		ans[2] |= 0x02
		return ans
	}
	addr := netip.MustParseAddr("192.0.2.1")
	return reply(h, &qq, dnsmessage.RCodeSuccess, &addr)
}

func parse(t *testing.T, msg []byte) (dnsmessage.RCode, []netip.Addr) {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(msg); err != nil {
		t.Fatal(err)
	}
	if m.ID != 7 || !m.Response {
		t.Errorf("header %+v", m.Header)
	}
	var addrs []netip.Addr
	for _, a := range m.Answers {
		if r, ok := a.Body.(*dnsmessage.AResource); ok {
			addrs = append(addrs, netip.AddrFrom4(r.A))
		}
	}
	return m.RCode, addrs
}

func TestZone(t *testing.T) {
	var forwarded []string
	s := server(t, func(_ context.Context, exit Exit, q []byte) ([]byte, error) {
		forwarded = exit.Upstreams
		return q, nil
	})
	for _, tc := range []struct {
		from  netip.Addr
		name  string
		typ   dnsmessage.Type
		rcode dnsmessage.RCode
		addr  string
	}{
		{boxA, "a.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "10.42.0.4"},
		{boxA, "A.Cyac.Internal.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "10.42.0.4"},
		{boxA, "proxy.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "10.42.0.3"},
		{boxA, "a.cyac.internal.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, ""},
		{boxA, "b.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{boxA, "x.a.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{boxB, "b.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "10.42.1.3"},
		{boxB, "a.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{proxy, "a.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "10.42.0.4"},
		{proxy, "b.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{other, "a.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeRefused, ""},
		{boxC, "c.cyac.internal.", dnsmessage.TypeA, dnsmessage.RCodeRefused, ""},
		{boxC, "example.com.", dnsmessage.TypeA, dnsmessage.RCodeRefused, ""},
	} {
		rcode, addrs := parse(t, s.Answer(context.Background(), tc.from, query(t, tc.name, tc.typ)))
		want := 0
		if tc.addr != "" {
			want = 1
		}
		if rcode != tc.rcode || len(addrs) != want || want == 1 && addrs[0].String() != tc.addr {
			t.Errorf("%v %s %v: %v %v, want %v %s", tc.from, tc.name, tc.typ, rcode, addrs, tc.rcode, tc.addr)
		}
	}
	if forwarded != nil {
		t.Errorf("zone question went upstream")
	}
	q := query(t, "example.com.", dnsmessage.TypeA)
	if ans := s.Answer(context.Background(), proxy, q); string(ans) != string(q) || len(forwarded) != 1 || forwarded[0] != "9.9.9.9" {
		t.Errorf("outside name not forwarded to DNS=: %v", forwarded)
	}
}

func TestNoZoneFile(t *testing.T) {
	s := &Server{File: filepath.Join(t.TempDir(), "none.json"), Forward: func(context.Context, Exit, []byte) ([]byte, error) {
		t.Error("forwarded without a zone")
		return nil, nil
	}}
	if rcode, _ := parse(t, s.Answer(context.Background(), boxA, query(t, "example.com.", dnsmessage.TypeA))); rcode != dnsmessage.RCodeRefused {
		t.Errorf("rcode %v", rcode)
	}
}

func TestUpstreamFails(t *testing.T) {
	s := server(t, func(context.Context, Exit, []byte) ([]byte, error) { return nil, errors.New("down") })
	if rcode, _ := parse(t, s.Answer(context.Background(), boxA, query(t, "example.com.", dnsmessage.TypeA))); rcode != dnsmessage.RCodeServerFailure {
		t.Errorf("rcode %v", rcode)
	}
	if s.Answer(context.Background(), boxA, []byte{1, 2, 3}) != nil {
		t.Error("answered garbage")
	}
}

func TestServe(t *testing.T) {
	s := server(t, nil)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Serve(ctx, pc, l)

	q := query(t, "a.cyac.internal.", dnsmessage.TypeA)
	for _, tc := range []struct{ net, addr string }{
		{"udp", pc.LocalAddr().String()},
		{"tcp", l.Addr().String()},
	} {
		ans, err := exchange(ctx, tc.net, netip.Addr{}, tc.addr, q)
		if err != nil {
			t.Fatalf("%s: %v", tc.net, err)
		}
		if rcode, _ := parse(t, ans); rcode != dnsmessage.RCodeRefused {
			t.Errorf("%s: %v", tc.net, rcode)
		}
	}
}

func TestForwardRetries(t *testing.T) {
	oldTry := udpTry
	udpTry = 50 * time.Millisecond
	t.Cleanup(func() { udpTry = oldTry })

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	l, err := net.Listen("tcp", pc.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var udp atomic.Int32
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if ip := from.(*net.UDPAddr).IP.String(); ip != "127.0.0.2" {
				t.Errorf("asked from %s", ip)
			}
			if udp.Add(1) > 1 { // first packet lost
				pc.WriteTo(fakeAnswer(buf[:n], true), from)
			}
		}
	}()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if q, err := readTCP(c); err == nil {
				_ = writeTCP(c, fakeAnswer(q, false))
			}
			c.Close()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ans, err := forward(ctx, netip.MustParseAddr("127.0.0.2"), []string{pc.LocalAddr().String()}, query(t, "example.com.", dnsmessage.TypeA))
	if err != nil {
		t.Fatal(err)
	}
	if _, addrs := parse(t, ans); len(addrs) != 1 || truncated(ans) || udp.Load() != 2 {
		t.Errorf("addrs %v, truncated %v, udp tries %d", addrs, truncated(ans), udp.Load())
	}
}

func TestCache(t *testing.T) {
	calls, fail := 0, false
	s := server(t, func(_ context.Context, _ Exit, q []byte) ([]byte, error) {
		calls++
		if fail {
			return nil, errors.New("down")
		}
		return fakeAnswer(q, false), nil
	})
	ask := func(id uint16) []byte {
		q := query(t, "Example.com.", dnsmessage.TypeA)
		q[0], q[1] = byte(id>>8), byte(id)
		ans := s.Answer(context.Background(), boxA, q)
		if ans[0] != q[0] || ans[1] != q[1] {
			t.Fatalf("answer has ID %x%x, want %x", ans[0], ans[1], id)
		}
		return ans
	}
	ask(1)
	if _, addrs := parse(t, ask(7)); len(addrs) != 1 || calls != 1 {
		t.Fatalf("fresh: addrs %v, %d calls", addrs, calls)
	}
	entries := s.cacheOf("").entries
	for k, e := range entries {
		e.fresh = time.Now().Add(-time.Second)
		entries[k] = e
	}
	fail = true
	if rcode, addrs := parse(t, ask(7)); rcode != dnsmessage.RCodeSuccess || len(addrs) != 1 || calls != 2 {
		t.Fatalf("stale: %v %v, %d calls", rcode, addrs, calls)
	}
	if rcode, _ := parse(t, s.Answer(context.Background(), boxA, query(t, "other.com.", dnsmessage.TypeA))); rcode != dnsmessage.RCodeServerFailure {
		t.Errorf("uncached failure: %v", rcode)
	}
}

func TestZoneTenant(t *testing.T) {
	c := loadConf(t, map[string]string{
		"default/out.cygateway": "[Gateway]\nKind=direct\n",
		"default/dev.cynetwork": "[Network]\nAttach=gateway:out\n",
		"default/web.cybox":     "[Box]\nImage=i\nNetwork=dev\n",
		"acme/out.cygateway":    "[Gateway]\nKind=direct\n",
		"acme/dev.cynetwork":    "[Network]\nAttach=gateway:out\n",
		"acme/web.cybox":        "[Box]\nImage=i\nNetwork=dev\n",
	})
	z := ZoneFor(c, c.Gateways["out.acme"])
	if len(z.Clients) != 1 || z.Clients[0].From != c.Networks["dev.acme"].Prefix() {
		t.Fatalf("clients = %+v", z.Clients)
	}
	if got := z.Clients[0].Names; len(got) != 1 || got["web.cyac.internal."] != c.Boxes["web.acme"].Address {
		t.Errorf("names = %v, want web.cyac.internal at %v", got, c.Boxes["web.acme"].Address)
	}
}

func TestCacheBypassAndHeaderChecks(t *testing.T) {
	calls := 0
	s := server(t, func(_ context.Context, _ Exit, q []byte) ([]byte, error) {
		calls++
		var p dnsmessage.Parser
		h, _ := p.Start(q)
		qq, _ := p.Question()
		if !h.RecursionDesired || h.CheckingDisabled {
			return reply(h, &qq, dnsmessage.RCodeSuccess, nil), nil
		}
		addr := netip.MustParseAddr("192.0.2.1")
		return reply(h, &qq, dnsmessage.RCodeSuccess, &addr), nil
	})
	build := func(h dnsmessage.Header, qs ...dnsmessage.Question) []byte {
		b := dnsmessage.NewBuilder(nil, h)
		b.StartQuestions()
		for _, q := range qs {
			b.Question(q)
		}
		msg, err := b.Finish()
		if err != nil {
			t.Fatal(err)
		}
		return msg
	}
	qq := dnsmessage.Question{Name: dnsmessage.MustNewName("example.com."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}

	// RD=0 and CD=1 must not poison the cache for RD=1, CD=0 clients.
	s.Answer(context.Background(), boxA, build(dnsmessage.Header{ID: 7, RecursionDesired: false}, qq))
	s.Answer(context.Background(), boxA, build(dnsmessage.Header{ID: 7, RecursionDesired: true, CheckingDisabled: true}, qq))
	if rcode, addrs := parse(t, s.Answer(context.Background(), boxA, build(dnsmessage.Header{ID: 7, RecursionDesired: true}, qq))); rcode != dnsmessage.RCodeSuccess || len(addrs) != 1 || calls != 3 {
		t.Fatalf("after RD=0/CD=1: rcode=%v addrs=%v calls=%d", rcode, addrs, calls)
	}

	// Non-query OpCode and QDCount != 1 are rejected before forwarding.
	if rcode, _ := parse(t, s.Answer(context.Background(), boxA, build(dnsmessage.Header{ID: 7, OpCode: 1, RecursionDesired: true}, qq))); rcode != dnsmessage.RCodeNotImplemented {
		t.Errorf("non-query opcode: got %v, want NOTIMP", rcode)
	}
	if rcode, _ := parse(t, s.Answer(context.Background(), boxA, build(dnsmessage.Header{ID: 7, RecursionDesired: true}, qq, qq))); rcode != dnsmessage.RCodeFormatError {
		t.Errorf("QDCount=2: got %v, want FORMERR", rcode)
	}
	if _, ok := cacheTTL(query(t, "example.com.", dnsmessage.TypeA)); ok {
		t.Error("cacheTTL accepted a query (QR=0)")
	}
}

func TestSlots(t *testing.T) {
	a, b := netip.MustParseAddr("10.42.0.3"), netip.MustParseAddr("10.42.0.4")
	l := newSlots(2)
	for i, want := range []bool{true, true, false} {
		if got := l.take(a); got != want {
			t.Errorf("take %d = %v, want %v", i+1, got, want)
		}
	}
	if !l.take(b) {
		t.Error("one client's share must not count for another")
	}
	l.release(a)
	if !l.take(a) {
		t.Error("a released slot should be free again")
	}
}

func TestTCPCannotStarveUDP(t *testing.T) {
	s := server(t, nil)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Serve(ctx, pc, l)

	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for range tcpPerClient + 4 {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}

	q := query(t, "a.cyac.internal.", dnsmessage.TypeA)
	ans, err := exchange(ctx, "udp", netip.Addr{}, pc.LocalAddr().String(), q)
	if err != nil {
		t.Fatalf("udp starved by tcp connections: %v", err)
	}
	if rcode, _ := parse(t, ans); rcode != dnsmessage.RCodeRefused {
		t.Errorf("udp rcode = %v, want REFUSED", rcode)
	}
}
