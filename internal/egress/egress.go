// Package egress lets boxes connect to the addresses they look up, and
// records these lookups and every connection to another address (see
// docs/specs/egress-audit.md). The rules are in each box's nftables table;
// this helper of the resolver (see package helper) maintains their sets.
package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/helper"
	"github.com/makethisright/cradle/internal/render"
)

// Report tells the helper at the other end of c about l.
func Report(c *helper.Client, l dns.Lookup) error {
	request, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return c.Call(string(request))
}

// Destination is where a box connected to. Port is 0 for protocols that
// have none.
type Destination struct {
	Address  netip.Addr `json:"address"`
	Protocol string     `json:"protocol"`
	Port     uint16     `json:"port,omitempty"`
}

// Helper serves one tenant.
type Helper struct {
	File   string // the router's zone file, which root writes
	Tenant string
	Sets   interface {
		// Allow lets the box with the given table connect to addrs, which
		// are all different.
		Allow(table string, addrs []netip.Addr) error
		// Unresolved is where the box connected to without a lookup, and
		// when first.
		Unresolved(table string) (map[Destination]time.Time, error)
	}
	Log *Log

	mu     sync.Mutex
	boxes  map[netip.Addr]string // as of loaded
	loaded time.Time
	failed map[string]failure // by box, for allow

	recorded map[string]map[Destination]time.Time // by box, for Collect
}

type failure struct {
	at  time.Time
	err error
}

func (h *Helper) table(box string) string {
	return render.BoxTable(conf.FullName(box, h.Tenant))
}

// Handle carries out one request, which is a dns.Lookup.
func (h *Helper) Handle(request string) error {
	var l dns.Lookup
	if err := json.Unmarshal([]byte(request), &l); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	box, err := h.boxAt(l.From)
	if err != nil {
		return err
	}
	// First, so that a box can't avoid the record by making the rest fail.
	if err := h.Log.lookup(box, l); err != nil {
		log.Printf("recording a lookup of %s: %v", box, err)
	}
	var public []netip.Addr
	for _, a := range l.Addresses {
		if render.Public(a) && !slices.Contains(public, a) {
			public = append(public, a)
		}
	}
	if len(public) > 0 {
		if err := h.allow(box, public); err != nil {
			return fmt.Errorf("allowing %s: %w", box, err)
		}
	}
	return nil
}

// boxAt is the name of the box at addr. It reads the zone again if it is
// more than a second old, or doesn't have the box.
func (h *Helper) boxAt(addr netip.Addr) (string, error) {
	box, ok := h.boxes[addr]
	if !ok || time.Since(h.loaded) > time.Second {
		z, err := dns.ReadZone(h.File)
		if err != nil {
			return "", err
		}
		h.boxes, h.loaded = z.Boxes(), time.Now()
		box, ok = h.boxes[addr]
	}
	if !ok {
		return "", fmt.Errorf("%s is not a box", addr)
	}
	return box, nil
}

// allow lets box connect to addrs. After an error, it tries again only
// after a second: a failed write takes the kernel milliseconds, and a box
// whose set is full could make the others wait.
func (h *Helper) allow(box string, addrs []netip.Addr) error {
	if f, ok := h.failed[box]; ok && time.Since(f.at) < time.Second {
		return f.err
	}
	err := h.Sets.Allow(h.table(box), addrs)
	if err == nil {
		delete(h.failed, box)
		return nil
	}
	if h.failed == nil {
		h.failed = map[string]failure{}
	}
	h.failed[box] = failure{time.Now(), err}
	return err
}

// Collect records connections without a lookup until ctx ends.
func (h *Helper) Collect(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		h.collect()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (h *Helper) collect() {
	z, err := dns.ReadZone(h.File)
	if err != nil {
		log.Print(err)
		return
	}
	now := map[string]map[Destination]time.Time{}
	for _, box := range z.Boxes() {
		found, err := h.Sets.Unresolved(h.table(box))
		if errors.Is(err, fs.ErrNotExist) {
			continue // the box isn't running
		} else if err != nil {
			log.Printf("reading the connections of %s: %v", box, err)
			now[box] = h.recorded[box]
			continue
		}
		now[box] = map[Destination]time.Time{}
		for d, first := range found {
			// An entry that expired and came back is a new connection. The
			// time is computed, so the same entry's can differ a little.
			if old, ok := h.recorded[box][d]; !ok || first.Sub(old) >= time.Minute {
				if err := h.Log.unresolved(box, d, first); err != nil {
					log.Printf("recording a connection of %s: %v", box, err)
					continue // and try again next time
				}
			}
			now[box][d] = first
		}
	}
	h.recorded = now
}
