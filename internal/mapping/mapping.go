// Package mapping lets a router's resolver, which has no privileges, set
// the real address behind a virtual IP. A helper in the same netns, with
// CAP_NET_ADMIN, does it on request over a Unix socket, and only for the
// virtual IPs in the router's zone and for public addresses.
//
// A request is a line "<virtual IP> <address>", and its answer a line
// that is empty, or says what went wrong.
package mapping

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cy/internal/dns"
	"github.com/makethisright/cy/internal/render"
)

const (
	maxLine = 512 // more than any request or answer needs
	timeout = 5 * time.Second
)

// Helper carries out requests.
type Helper struct {
	File string // the router's zone file, which root writes
	Exec func(render.Step) error
}

// Serve answers requests on l's connections until l is closed.
func (h *Helper) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		} else if err != nil {
			return err
		}
		go h.serve(c)
	}
}

func (h *Helper) serve(c net.Conn) {
	defer c.Close()
	in := bufio.NewScanner(c)
	in.Buffer(nil, maxLine)
	for in.Scan() {
		answer := ""
		if err := h.set(in.Text()); err != nil {
			answer = strings.ReplaceAll(err.Error(), "\n", " ")
			answer = answer[:min(len(answer), maxLine/2)]
		}
		if _, err := c.Write([]byte(answer + "\n")); err != nil {
			return
		}
	}
}

func (h *Helper) set(request string) error {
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
	data, err := os.ReadFile(h.File)
	if err != nil {
		return err
	}
	var z dns.Zone
	if err := json.Unmarshal(data, &z); err != nil {
		return err
	}
	if !z.Maps(vip) {
		return fmt.Errorf("%s is not the virtual IP of a name routed to an exit", vip)
	}
	return h.Exec(render.MapStep(vip, addr))
}

// ErrLost means the connection to the helper is gone, and that every later
// call fails too.
var ErrLost = errors.New("lost the mapping helper")

// Client sends requests on a connection to a Helper.
type Client struct {
	mu sync.Mutex
	c  net.Conn
	r  *bufio.Reader
}

// NewClient uses c, which nothing else may use.
func NewClient(c net.Conn) *Client {
	return &Client{c: c, r: bufio.NewReaderSize(c, maxLine)}
}

// Map makes vip lead to addr. After an error of the connection itself, it
// gives up on it (ErrLost): an answer could belong to an earlier request.
func (c *Client) Map(vip, addr netip.Addr) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.c.SetDeadline(time.Now().Add(timeout))
	_, err := fmt.Fprintf(c.c, "%s %s\n", vip, addr)
	var answer string
	if err == nil {
		answer, err = c.r.ReadString('\n')
	}
	if err != nil {
		c.c.Close()
		return fmt.Errorf("%w: %w", ErrLost, err)
	}
	if answer = strings.TrimSpace(answer); answer != "" {
		return errors.New(answer)
	}
	return nil
}
