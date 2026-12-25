package run

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/driver"
)

// What the daemon needs to see of a box that a unit runs: whether it
// is up, and where its console is. None of this changes anything.

// Running returns the runtime and the machine to reach name through, or
// nil if it isn't running.
func (r *Runner) Running(name string) (driver.Runtime, *driver.Machine) {
	m := r.bare(name)
	if r.Runtime == nil || !r.Runtime.Running(m) {
		return nil, nil
	}
	return r.Runtime, m
}

// Dial connects to port on the running box name, from inside it (see
// driver.Runtime.Dial); addr is its address.
func (r *Runner) Dial(name string, addr netip.AddrPort) (net.Conn, error) {
	rt, m := r.Running(name)
	if rt == nil {
		return nil, fmt.Errorf("box %s isn't running", name)
	}
	return rt.Dial(m, addr)
}

// Image returns the image defaults saved when name's disk was
// seeded, or nil before the first start.
func (r *Runner) Image(name string) *box.Record {
	b, err := loadImage(imagePath(r.store(), name))
	if err != nil {
		return nil
	}
	return b
}

// Console returns the paths of name's console log and input FIFO.
func (r *Runner) Console(name string) (log, in string) {
	m := r.bare(name)
	return m.ConsoleLog, m.ConsoleIn
}
