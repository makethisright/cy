package edge

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/proxy"
)

const defaultGrace = 60 * time.Second

type portKey struct {
	Peer, Tenant, Box, Name string
}

type claim struct {
	key     portKey
	expires time.Time // zero while active; non-zero during disconnect grace window
}

// Allocator assigns first-come-first-served hostnames under Domain for
// tunneled ports, generating deterministic fallback suffixes on collision.
type Allocator struct {
	Domain string
	Grace  time.Duration
	Now    func() time.Time

	mu         sync.Mutex
	claims     map[string]claim // hostname -> claim
	localHosts map[string]bool  // reserved by local proxy on combined nodes
}

func newAllocator(domain string) *Allocator {
	return &Allocator{
		Domain:     strings.TrimSuffix(strings.ToLower(domain), "."),
		Grace:      defaultGrace,
		Now:        time.Now,
		claims:     map[string]claim{},
		localHosts: map[string]bool{},
	}
}

// ReserveLocal records hostnames owned by the local proxy on a combined node
// so tunneled ports never collide with local boxes.
func (a *Allocator) ReserveLocal(hosts map[string]proxy.HostRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	local := make(map[string]bool, len(hosts))
	for h := range hosts {
		local[strings.ToLower(h)] = true
	}
	a.localHosts = local
}

// Sync reconciles peer's currently exposed ports against the live claim table,
// returning ("<box>/<port>" -> hostname, hostname -> HostRecord).
func (a *Allocator) Sync(peer string, incoming map[string]proxy.HostRecord) (map[string]string, map[string]proxy.HostRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(a.Now())

	wanted := make(map[portKey]proxy.HostRecord, len(incoming))
	keys := make([]portKey, 0, len(incoming))
	for _, rec := range incoming {
		k := portKey{Peer: peer, Tenant: rec.Tenant, Box: rec.Box, Name: rec.Name}
		if _, dup := wanted[k]; !dup {
			keys = append(keys, k)
		}
		wanted[k] = rec
	}
	slices.SortFunc(keys, func(x, y portKey) int {
		return cmp.Or(cmp.Compare(x.Tenant, y.Tenant), cmp.Compare(x.Box, y.Box), cmp.Compare(x.Name, y.Name))
	})

	// Release claims for ports this peer no longer exposes.
	for h, cl := range a.claims {
		if cl.key.Peer == peer {
			if _, keep := wanted[cl.key]; !keep {
				delete(a.claims, h)
			}
		}
	}

	assigned := make(map[string]string, len(keys))
	hosts := make(map[string]proxy.HostRecord, len(keys))
	for _, k := range keys {
		rec := wanted[k]
		h := a.assignLocked(k)
		rec.Edge = proxy.RemoteEdge
		assigned[k.Box+"/"+k.Name] = h
		hosts[h] = rec
	}
	return assigned, hosts
}

func (a *Allocator) assignLocked(k portKey) string {
	for h, cl := range a.claims {
		if cl.key == k {
			if !a.localHosts[h] {
				a.claims[h] = claim{key: k} // clear any grace expiry
				return h
			}
			delete(a.claims, h)
			break
		}
	}
	for attempt := -1; ; attempt++ {
		box := k.Box
		if attempt >= 0 {
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s/%d", k.Peer, k.Tenant, k.Box, k.Name, attempt)))
			box += "-" + hex.EncodeToString(sum[:2])
		}
		candidate := proxy.Host(k.Name, box, a.Domain)
		if !a.localHosts[candidate] {
			if _, taken := a.claims[candidate]; !taken {
				a.claims[candidate] = claim{key: k}
				return candidate
			}
		}
	}
}

// PeerDisconnected puts all of peer's active claims into the grace window.
func (a *Allocator) PeerDisconnected(peer string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	exp := a.Now().Add(a.Grace)
	for h, cl := range a.claims {
		if cl.key.Peer == peer && cl.expires.IsZero() {
			cl.expires = exp
			a.claims[h] = cl
		}
	}
}

// Sweep removes expired grace-window claims.
func (a *Allocator) Sweep() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(a.Now())
}

func (a *Allocator) sweepLocked(now time.Time) {
	for h, cl := range a.claims {
		if !cl.expires.IsZero() && !now.Before(cl.expires) {
			delete(a.claims, h)
		}
	}
}
