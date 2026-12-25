package egress

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/google/nftables"

	"github.com/makethisright/cradle/internal/render"
)

// Sets is the sets in the boxes' tables, in the netns that the process is
// in. It uses netlink and not nft, because it writes before every answer to
// a box, and starting a process takes many times as long as the write.
type Sets struct {
	mu sync.Mutex
	c  *nftables.Conn // nil until the first use, and after an error
}

// use calls f with the connection. After an error, that can hold answers
// that nothing read, so the next call gets a new one.
func (s *Sets) use(f func(*nftables.Conn) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		c, err := nftables.New(nftables.AsLasting())
		if err != nil {
			return err
		}
		s.c = c
	}
	err := f(s.c)
	if err != nil {
		old := s.c
		s.c = nil
		go old.CloseLasting() // takes milliseconds
	}
	return err
}

func set(table, name string) *nftables.Set {
	return &nftables.Set{
		Table:      &nftables.Table{Name: table, Family: nftables.TableFamilyBridge},
		Name:       name,
		HasTimeout: true,
	}
}

// Allow adds addrs, which must all be different, or restarts the timeout of
// those that are there. The kernel does that only for a new entry, so each
// is added, in case it is missing, then deleted and added again, all in one
// transaction.
func (s *Sets) Allow(table string, addrs []netip.Addr) error {
	resolved := set(table, render.Resolved)
	var entries []nftables.SetElement
	for _, a := range addrs {
		entries = append(entries, nftables.SetElement{Key: a.AsSlice()})
	}
	return s.use(func(c *nftables.Conn) error {
		if err := c.SetAddElements(resolved, entries); err != nil {
			return err
		}
		if err := c.SetDeleteElements(resolved, entries); err != nil {
			return err
		}
		if err := c.SetAddElements(resolved, entries); err != nil {
			return err
		}
		return c.Flush()
	})
}

// Unresolved is where the box connected to without a lookup, and when
// first. The error is fs.ErrNotExist if the box isn't running.
func (s *Sets) Unresolved(table string) (map[Destination]time.Time, error) {
	unresolved := set(table, render.Unresolved)
	var entries []nftables.SetElement
	missing := false
	err := s.use(func(c *nftables.Conn) error {
		// GetSetElements doesn't wrap the error that says that it is missing.
		_, err := c.GetSetByName(unresolved.Table, unresolved.Name)
		if errors.Is(err, fs.ErrNotExist) {
			missing = true // normal for a stopped box: keep the connection
			return nil
		} else if err != nil {
			return err
		}
		entries, err = c.GetSetElements(unresolved)
		return err
	})
	if missing {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := map[Destination]time.Time{}
	for _, e := range entries {
		// The key is address, protocol and port, each padded to 4 bytes.
		if len(e.Key) != 12 {
			continue
		}
		d := Destination{
			Address:  netip.AddrFrom4([4]byte(e.Key)),
			Protocol: protocol(e.Key[4]),
			Port:     binary.BigEndian.Uint16(e.Key[8:]),
		}
		age := render.UnresolvedFor - e.Expires
		out[d] = now.Add(-age)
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
