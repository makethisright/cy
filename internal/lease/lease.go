// Package lease hands networks, gateways, services and routes the sticky numbers that
// pick their addresses and interface names. Each lease is a file,
// <dir>/<pool>/<number>, holding its owner (empty when freed; mtime records
// when it was freed so the oldest-freed number is reused after never-used ones).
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
	"syscall"
	"time"

	"github.com/makethisright/cy/internal/conf"
)

// VIP is the kind that owns the lease of a virtual IP. Its name is
// <service>/<routed name>.
const VIP = "vip"

type slot struct {
	owner string
	mod   time.Time
}

// Assign gives every object in c its numbers, freeing leases whose owner
// neither is in c nor is reported live.
func Assign(dir string, c *conf.Config, live func(kind, name string) bool) error {
	return assign(dir, c, live)
}

// Read fills in the numbers objects in c already hold, changing no lease.
func Read(dir string, c *conf.Config) error { return assign(dir, c, nil) }

func assign(dir string, c *conf.Config, live func(kind, name string) bool) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	how := syscall.LOCK_EX
	if live == nil {
		how = syscall.LOCK_SH
	}
	if err := syscall.Flock(int(lock.Fd()), how); err != nil {
		return err
	}

	type want struct {
		pool, owner string
		min, max    int
		set         func(int)
	}
	// Networks come first so each box's network already has its Index when set runs.
	var wants []want
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		n := c.Networks[name]
		wants = append(wants, want{"network", conf.KindNetwork + "/" + name, 0, conf.MaxNetworkIndex, func(i int) { n.Index = i }})
	}
	for _, name := range slices.Sorted(maps.Keys(c.Gateways)) {
		g := c.Gateways[name]
		wants = append(wants, want{"gateway", conf.KindGateway + "/" + name, 0, conf.MaxLinkIndex, func(i int) { g.Index = i }})
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		if s.Direct {
			// Its uplink /31 is in the same range as a direct gateway's.
			if c.Linked(s) {
				wants = append(wants, want{"gateway", conf.KindService + "/" + name, 0, conf.MaxLinkIndex, func(i int) { s.Index = i }})
			}
			continue
		}
		s.Octets = map[string]byte{}
		wants = append(wants, want{"service", conf.KindService + "/" + name, 0, conf.MaxLinkIndex, func(i int) { s.Index = i }})
		for _, net := range c.AttachedBy(name) {
			wants = append(wants, want{"on-" + net, conf.KindService + "/" + name, conf.FirstMember, conf.LastMember,
				func(i int) { s.Octets[net] = byte(i) }})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		b := c.Boxes[name]
		wants = append(wants, want{"on-" + b.Network, conf.KindBox + "/" + name, conf.FirstMember, conf.LastMember,
			func(i int) { b.Address = c.Networks[b.Network].Addr(byte(i)) }})
	}
	c.VIPs = map[conf.Route]netip.Addr{}
	for _, r := range c.NameRoutes() {
		wants = append(wants, want{"vip", VIP + "/" + r.Service + "/" + r.Name, 1, conf.MaxVIPIndex,
			func(i int) { c.VIPs[r] = conf.VIPAddr(i) }})
	}

	cache := map[string]map[int]slot{}
	loadPool := func(name string) (map[int]slot, error) {
		if m, ok := cache[name]; ok {
			return m, nil
		}
		m, err := readPool(filepath.Join(dir, name))
		if err == nil {
			cache[name] = m
		}
		return m, err
	}

	if live != nil {
		wanted := map[string]map[string]bool{}
		for _, w := range wants {
			if wanted[w.pool] == nil {
				wanted[w.pool] = map[string]bool{}
			}
			wanted[w.pool][w.owner] = true
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			held, err := loadPool(e.Name())
			if err != nil {
				return err
			}
			for i, sl := range held {
				kind, name, _ := strings.Cut(sl.owner, "/")
				if sl.owner == "" || wanted[e.Name()][sl.owner] || live(kind, name) {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, e.Name(), strconv.Itoa(i)), nil, 0o600); err != nil {
					return err
				}
				held[i] = slot{mod: time.Now()}
			}
		}
	}

	for _, w := range wants {
		held, err := loadPool(w.pool)
		if err != nil {
			return err
		}
		i, err := take(filepath.Join(dir, w.pool), held, w.owner, w.min, w.max, live != nil)
		if err != nil {
			return err
		}
		if i >= 0 {
			w.set(i)
		}
	}
	return nil
}

func take(pool string, held map[int]slot, owner string, min, max int, create bool) (int, error) {
	for i, sl := range held {
		if sl.owner == owner {
			return i, nil
		}
	}
	if !create {
		return -1, nil
	}
	if err := os.MkdirAll(pool, 0o700); err != nil {
		return 0, err
	}
	pick, oldest := -1, time.Time{}
	for i := min; i <= max; i++ {
		sl, used := held[i]
		if !used {
			pick = i // never used: best
			break
		}
		if sl.owner == "" && (pick < 0 || sl.mod.Before(oldest)) {
			pick, oldest = i, sl.mod
		}
	}
	if pick < 0 {
		return 0, fmt.Errorf("%s: no free lease for %s (%d to %d all taken)", filepath.Base(pool), owner, min, max)
	}
	if err := os.WriteFile(filepath.Join(pool, strconv.Itoa(pick)), []byte(owner), 0o600); err != nil {
		return 0, err
	}
	held[pick] = slot{owner: owner}
	return pick, nil
}

func readPool(pool string) (map[int]slot, error) {
	held := map[int]slot{}
	entries, err := os.ReadDir(pool)
	if errors.Is(err, os.ErrNotExist) {
		return held, nil
	} else if err != nil {
		return nil, err
	}
	for _, e := range entries {
		i, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(pool, e.Name()))
		if err != nil {
			return nil, err
		}
		fi, err := e.Info()
		if err != nil {
			return nil, err
		}
		held[i] = slot{owner: string(data), mod: fi.ModTime()}
	}
	return held, nil
}
