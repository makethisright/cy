package egress

import (
	"encoding/binary"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/google/nftables"

	"github.com/makethisright/cy/internal/render"
)

// Sets is the sets in the boxes' tables. It uses netlink and not nft,
// because it writes before every answer to a box, and starting a process
// takes a hundred times as long as the write.
type Sets struct {
	mu sync.Mutex
	c  *nftables.Conn
}

// OpenSets opens the sets of the netns that the process is in.
func OpenSets() (*Sets, error) {
	c, err := nftables.New(nftables.AsLasting())
	return &Sets{c: c}, err
}

func set(table, name string) *nftables.Set {
	return &nftables.Set{
		Table:      &nftables.Table{Name: table, Family: nftables.TableFamilyBridge},
		Name:       name,
		HasTimeout: true,
	}
}

// Allow adds addrs, which must all be different, or restarts the timeout of those that are there. The
// kernel does that only for a new entry, so each is added, in case it is
// missing, then deleted and added again, all in one transaction.
func (s *Sets) Allow(table string, addrs []netip.Addr) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	resolved := set(table, render.Resolved)
	var entries []nftables.SetElement
	for _, a := range addrs {
		entries = append(entries, nftables.SetElement{Key: a.AsSlice()})
	}
	for _, change := range []func(*nftables.Set, []nftables.SetElement) error{
		s.c.SetAddElements, s.c.SetDeleteElements, s.c.SetAddElements,
	} {
		if err := change(resolved, entries); err != nil {
			return err
		}
	}
	return s.c.Flush()
}

// Unresolved is where the box connected to without a lookup, and when
// first.
func (s *Sets) Unresolved(table string) (map[Destination]time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unresolved := set(table, render.Unresolved)
	// GetSetElements doesn't wrap the error that says that it is missing.
	if _, err := s.c.GetSetByName(unresolved.Table, unresolved.Name); err != nil {
		return nil, err
	}
	entries, err := s.c.GetSetElements(unresolved)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := map[Destination]time.Time{}
	for _, e := range entries {
		if len(e.Key) != 12 { // three fields, each padded to 4 bytes
			continue
		}
		d := Destination{netip.AddrFrom4([4]byte(e.Key)), protocol(e.Key[4]), binary.BigEndian.Uint16(e.Key[8:])}
		out[d] = now.Add(e.Expires - render.UnresolvedFor)
	}
	return out, nil
}

func protocol(n byte) string {
	switch n {
	case 1:
		return "icmp"
	case 6:
		return "tcp"
	case 17:
		return "udp"
	}
	return strconv.Itoa(int(n))
}
