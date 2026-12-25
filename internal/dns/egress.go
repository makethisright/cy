package dns

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/render"
)

// Lookup is what a box learns from an answer.
type Lookup struct {
	From      netip.Addr   `json:"from"`
	Name      string       `json:"name"`
	Type      string       `json:"type"`
	Addresses []netip.Addr `json:"addresses"`
}

// longestTTL makes an address leave a box's cache well before it leaves
// the set of addresses the box may connect to.
const longestTTL = uint32(render.ResolvedFor / 2 / time.Second)

// maxAddresses is more than any useful answer has. Without a limit, one box
// could make the helper busy with thousands of addresses, while the others
// wait.
const maxAddresses = 64

// firefoxCanary is the name that Firefox looks up to learn whether it may
// use its own resolver. It uses the system's if the name doesn't exist.
const firefoxCanary = "use-application-dns.net."

// report tells the egress helper what ans says before from, a box of
// client, gets it. If that fails and client enforces it, the answer is a
// failure: connections to its addresses would be dropped.
func (s *Server) report(client *Client, from netip.Addr, h dnsmessage.Header, q *dnsmessage.Question, ans []byte) []byte {
	if client.Egress == "" || ans == nil {
		return ans
	}
	capped, addrs, err := learn(ans)
	if err == nil {
		ans = capped
	}
	// Also after an error, so that the lookup is recorded.
	if s.Resolved == nil {
		err = errors.New("no egress helper")
	} else {
		err = errors.Join(err, s.Resolved(Lookup{from, strings.ToLower(q.Name.String()), strings.TrimPrefix(q.Type.String(), "Type"), addrs}))
	}
	if err != nil {
		s.logf("reporting %s %s for %s: %v", q.Name, q.Type, from, err)
		if client.Egress == conf.Enforce {
			return reply(h, q, dnsmessage.RCodeServerFailure, nil)
		}
	}
	return ans
}

// learn returns msg with no TTL over longestTTL, and every IPv4 address in
// it. If there are more than maxAddresses, it returns the first ones and an
// error.
func learn(msg []byte) ([]byte, []netip.Addr, error) {
	addrs, lowered := []netip.Addr{}, false
	var m dnsmessage.Message
	if err := m.Unpack(msg); err != nil {
		return nil, addrs, err
	}
	for _, section := range [][]dnsmessage.Resource{m.Answers, m.Authorities, m.Additionals} {
		for i := range section {
			r := &section[i]
			if r.Header.Type == dnsmessage.TypeOPT {
				continue // its TTL field holds flags
			}
			if r.Header.TTL > longestTTL {
				r.Header.TTL, lowered = longestTTL, true
			}
			switch b := r.Body.(type) {
			case *dnsmessage.AResource:
				addrs = append(addrs, netip.AddrFrom4(b.A))
			case *dnsmessage.SVCBResource:
				addrs = append(addrs, hints(b)...)
			case *dnsmessage.HTTPSResource:
				addrs = append(addrs, hints(&b.SVCBResource)...)
			}
		}
	}
	if len(addrs) > maxAddresses {
		return nil, addrs[:maxAddresses], fmt.Errorf("%d addresses", len(addrs))
	}
	if !lowered {
		return msg, addrs, nil
	}
	msg, err := m.Pack()
	return msg, addrs, err
}

// hints is the IPv4 addresses that r suggests to connect to.
func hints(r *dnsmessage.SVCBResource) []netip.Addr {
	v, _ := r.GetParam(dnsmessage.SVCParamIPv4Hint)
	var out []netip.Addr
	for ; len(v) >= 4; v = v[4:] {
		out = append(out, netip.AddrFrom4([4]byte(v)))
	}
	return out
}

// ReadZone reads a router's zone file.
func ReadZone(file string) (Zone, error) {
	var z Zone
	data, err := os.ReadFile(file)
	if err != nil {
		return z, err
	}
	return z, json.Unmarshal(data, &z)
}

// Boxes is the names of the boxes whose lookups are reported, by address.
func (z Zone) Boxes() map[netip.Addr]string {
	out := map[netip.Addr]string{}
	for _, cl := range z.Clients {
		if cl.Egress == "" {
			continue
		}
		for name, addr := range cl.Names {
			if box, ok := strings.CutSuffix(name, "."+zone); ok && cl.From.Contains(addr) {
				out[addr] = box
			}
		}
	}
	return out
}
