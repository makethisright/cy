// Package mapping lets a router's resolver set the real address behind a
// virtual IP. A helper in the same netns, with CAP_NET_ADMIN, does it on
// request (see package helper), and only for the virtual IPs in the
// router's zone and for public addresses. A request is
// "<virtual IP> <address>".
package mapping

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/helper"
	"github.com/makethisright/cradle/internal/render"
)

// Helper carries out requests.
type Helper struct {
	File string // the router's zone file, which root writes
	Exec func(render.Step) error
}

// Handle carries out one request.
func (h *Helper) Handle(request string) error {
	v, a, _ := strings.Cut(request, " ")
	vip, err := netip.ParseAddr(v)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(a)
	if err != nil {
		return err
	}
	if !render.Public(addr) {
		return fmt.Errorf("%s is not a public address", addr)
	}
	z, err := dns.ReadZone(h.File)
	if err != nil {
		return err
	}
	if !z.Maps(vip) {
		return fmt.Errorf("%s is not the virtual IP of a name routed to an exit", vip)
	}
	return h.Exec(render.MapStep(vip, addr))
}

// Map asks the helper at the other end of c to make vip lead to addr.
func Map(c *helper.Client, vip, addr netip.Addr) error {
	return c.Call(vip.String() + " " + addr.String())
}
