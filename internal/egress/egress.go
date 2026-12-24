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
	"time"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/dns"
	"github.com/makethisright/cy/internal/helper"
	"github.com/makethisright/cy/internal/render"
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

	recorded map[string]map[Destination]time.Time // by box, for Collect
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
	z, err := dns.ReadZone(h.File)
	if err != nil {
		return err
	}
	box, ok := z.Boxes()[l.From]
	if !ok {
		return fmt.Errorf("%s is not a box", l.From)
	}
	var public []netip.Addr
	for _, a := range l.Addresses {
		if render.Public(a) && !slices.Contains(public, a) {
			public = append(public, a)
		}
	}
	if len(public) > 0 {
		if err := h.Sets.Allow(h.table(box), public); err != nil {
			return fmt.Errorf("allowing %s: %w", box, err)
		}
	}
	if err := h.Log.lookup(box, l); err != nil {
		log.Printf("recording a lookup of %s: %v", box, err)
	}
	return nil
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
			found = h.recorded[box]
		}
		now[box] = found
		for d, first := range found {
			// An entry that expired and came back is a new connection. The
			// time is computed, so the same entry's can differ a little.
			if old, ok := h.recorded[box][d]; ok && first.Sub(old) < time.Minute {
				continue
			}
			if err := h.Log.unresolved(box, d, first); err != nil {
				log.Printf("recording a connection of %s: %v", box, err)
			}
		}
	}
	h.recorded = now
}
