// Package lease hands networks, services, boxes and routes the sticky numbers that
// pick their addresses and interface names. Package state keeps them.
package lease

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/makethisright/cy/internal/conf"
)

// VIP is the kind that owns the lease of a virtual IP. Its name is
// <service>/<routed name>.
const VIP = "vip"

// Slot is a number that was leased at some time. Once it is free, Owner is
// empty and Freed says since when: numbers that were never used go first, and
// then the one freed longest ago.
type Slot struct {
	Owner string // <kind>/<name>
	Freed time.Time
}

// Pools is every slot, by pool and number.
type Pools map[string]map[int]Slot

type want struct {
	pool, owner string
	min, max    int
	set         func(int)
}

// wants lists the numbers that the objects in c have. Networks come first, so
// each box's network already has its Index when set runs.
func wants(c *conf.Config) []want {
	var out []want
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		n := c.Networks[name]
		out = append(out, want{"network", conf.KindNetwork + "/" + name, 0, conf.MaxNetworkIndex, func(i int) { n.Index = i }})
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		pool := "service"
		if s.Direct {
			pool = "direct" // its uplink's /31 is in another range
		}
		if c.Linked(s) {
			out = append(out, want{pool, conf.KindService + "/" + name, 0, conf.MaxLinkIndex, func(i int) { s.Index = i }})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		b := c.Boxes[name]
		out = append(out, want{"on-" + b.Network, conf.KindBox + "/" + name, conf.FirstMember, conf.LastMember,
			func(i int) { b.Address = c.Networks[b.Network].Addr(byte(i)) }})
	}
	c.VIPs = map[conf.Route]netip.Addr{}
	for _, r := range c.NameRoutes() {
		out = append(out, want{"vip", VIP + "/" + r.Service + "/" + r.Name, 1, conf.MaxVIPIndex,
			func(i int) { c.VIPs[r] = conf.VIPAddr(i) }})
	}
	return out
}

// Assign gives every object in c its numbers, and frees those whose owner
// neither is in c nor is reported live.
func (p Pools) Assign(c *conf.Config, live func(kind, name string) bool) error {
	wants := wants(c)
	wanted := map[[2]string]bool{}
	for _, w := range wants {
		wanted[[2]string{w.pool, w.owner}] = true
	}
	now := time.Now()
	for pool, slots := range p {
		for i, sl := range slots {
			kind, name, _ := strings.Cut(sl.Owner, "/")
			if sl.Owner != "" && !wanted[[2]string{pool, sl.Owner}] && !live(kind, name) {
				slots[i] = Slot{Freed: now}
			}
		}
	}
	for _, w := range wants {
		i, err := p.take(w)
		if err != nil {
			return err
		}
		w.set(i)
	}
	return nil
}

// Read fills in the numbers that objects in c already have.
func (p Pools) Read(c *conf.Config) {
	for _, w := range wants(c) {
		if i, ok := find(p[w.pool], w.owner); ok {
			w.set(i)
		}
	}
}

func find(slots map[int]Slot, owner string) (int, bool) {
	for i, sl := range slots {
		if sl.Owner == owner {
			return i, true
		}
	}
	return 0, false
}

func (p Pools) take(w want) (int, error) {
	slots := p[w.pool]
	if i, ok := find(slots, w.owner); ok {
		return i, nil
	}
	pick, oldest := -1, time.Time{}
	for i := w.min; i <= w.max; i++ {
		sl, used := slots[i]
		if !used {
			pick = i // never used: best
			break
		}
		if sl.Owner == "" && (pick < 0 || sl.Freed.Before(oldest)) {
			pick, oldest = i, sl.Freed
		}
	}
	if pick < 0 {
		return 0, fmt.Errorf("%s: no free lease for %s (%d to %d all taken)", w.pool, w.owner, w.min, w.max)
	}
	if slots == nil {
		slots = map[int]Slot{}
		p[w.pool] = slots
	}
	slots[pick] = Slot{Owner: w.owner}
	return pick, nil
}

// ReadDir reads the leases that were files <dir>/<pool>/<number> before cyac
// had a database. A file contains the owner, and is empty if the number is
// free; its mtime is then when it was freed.
func ReadDir(dir string) (Pools, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*", "*"))
	if err != nil {
		return nil, err
	}
	p := Pools{}
	for _, path := range files {
		i, err := strconv.Atoi(filepath.Base(path))
		if err != nil {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		fi, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		pool := filepath.Base(filepath.Dir(path))
		if p[pool] == nil {
			p[pool] = map[int]Slot{}
		}
		sl := Slot{Owner: string(data)}
		if sl.Owner == "" {
			sl.Freed = fi.ModTime()
		} else if _, dup := find(p[pool], sl.Owner); dup {
			return nil, errors.New(path + ": " + sl.Owner + " has two leases")
		}
		p[pool][i] = sl
	}
	return p, nil
}
