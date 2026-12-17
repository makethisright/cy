package edge

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cy/internal/proxy"
)

// DefaultGrace is how long a disconnected peer's hostname claims are held
// across reconnects before another peer can take them.
const DefaultGrace = 60 * time.Second

// PortKey uniquely identifies an exposed port on a connected peer.
type PortKey struct {
	Peer   string
	Tenant string
	Box    string
	Name   string
}

type claim struct {
	key     PortKey
	expires time.Time // zero while active; non-zero during disconnect grace window
}

// Allocator assigns first-come-first-served hostnames under Domain for
// tunneled ports, generating deterministic fallback suffixes on collision.
type Allocator struct {
	Domain string
	Grace  time.Duration
	Now    func() time.Time

	mu         sync.Mutex
	claims     map[string]claim   // hostname -> claim
	byKey      map[PortKey]string // PortKey -> hostname
	localHosts map[string]bool    // reserved by local proxy on combined nodes
}

// NewAllocator creates a hostname allocator for domain.
func NewAllocator(domain string) *Allocator {
	return &Allocator{
		Domain:     strings.TrimSuffix(strings.ToLower(domain), "."),
		Grace:      DefaultGrace,
		Now:        time.Now,
		claims:     map[string]claim{},
		byKey:      map[PortKey]string{},
		localHosts: map[string]bool{},
	}
}

func (a *Allocator) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Allocator) grace() time.Duration {
	if a.Grace > 0 {
		return a.Grace
	}
	return DefaultGrace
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

// Sync reconciles peer's currently exposed ports against the live claim table.
// It returns:
//   - assigned: "<box>/<port>" -> assigned hostname (for StateAck.Hosts)
//   - hosts: assigned hostname -> HostRecord (for proxy.State.Hosts)
func (a *Allocator) Sync(peer string, incoming map[string]proxy.HostRecord) (map[string]string, map[string]proxy.HostRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.sweepLocked(now)

	// Deduplicate incoming records by PortKey and sort deterministically.
	wanted := make(map[PortKey]proxy.HostRecord, len(incoming))
	keys := make([]PortKey, 0, len(incoming))
	for _, rec := range incoming {
		k := PortKey{Peer: peer, Tenant: rec.Tenant, Box: rec.Box, Name: rec.Name}
		if _, dup := wanted[k]; !dup {
			keys = append(keys, k)
		}
		wanted[k] = rec
	}
	slices.SortFunc(keys, func(x, y PortKey) int {
		if c := cmp.Compare(x.Tenant, y.Tenant); c != 0 {
			return c
		}
		if c := cmp.Compare(x.Box, y.Box); c != 0 {
			return c
		}
		return cmp.Compare(x.Name, y.Name)
	})

	// Release claims for ports this peer no longer exposes.
	for k, h := range maps.Clone(a.byKey) {
		if k.Peer != peer {
			continue
		}
		if _, keep := wanted[k]; !keep {
			delete(a.byKey, k)
			if cl, ok := a.claims[h]; ok && cl.key == k {
				delete(a.claims, h)
			}
		}
	}

	assigned := make(map[string]string, len(keys))
	hosts := make(map[string]proxy.HostRecord, len(keys))
	for _, k := range keys {
		rec := wanted[k]
		h := a.assignLocked(k, now)
		rec.Edge = proxy.RemoteEdge
		assigned[k.Box+"/"+k.Name] = h
		hosts[h] = rec
	}
	return assigned, hosts
}

func (a *Allocator) assignLocked(k PortKey, now time.Time) string {
	// Keep existing claim if it doesn't collide with a local host.
	if h, ok := a.byKey[k]; ok && !a.localHosts[h] {
		a.claims[h] = claim{key: k} // clear any grace expiry
		return h
	}
	if old, ok := a.byKey[k]; ok {
		delete(a.byKey, k)
		if cl, ok := a.claims[old]; ok && cl.key == k {
			delete(a.claims, old)
		}
	}

	preferred := proxy.Host(k.Name, k.Box, a.Domain)
	if a.availableLocked(preferred, k, now) {
		a.claims[preferred] = claim{key: k}
		a.byKey[k] = preferred
		return preferred
	}

	// Deterministic fallback: <port>.<box>-<4hex>.<domain>.
	for attempt := 0; ; attempt++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s/%d", k.Peer, k.Tenant, k.Box, k.Name, attempt)))
		suffix := hex.EncodeToString(sum[:2])
		candidate := proxy.Host(k.Name, k.Box+"-"+suffix, a.Domain)
		if a.availableLocked(candidate, k, now) {
			a.claims[candidate] = claim{key: k}
			a.byKey[k] = candidate
			return candidate
		}
	}
}

func (a *Allocator) availableLocked(host string, k PortKey, now time.Time) bool {
	if a.localHosts[host] {
		return false
	}
	cl, taken := a.claims[host]
	if !taken {
		return true
	}
	if cl.key == k {
		return true
	}
	return !cl.expires.IsZero() && !now.Before(cl.expires)
}

// PeerDisconnected puts all of peer's active claims into the grace window.
func (a *Allocator) PeerDisconnected(peer string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	exp := a.now().Add(a.grace())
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
	a.sweepLocked(a.now())
}

func (a *Allocator) sweepLocked(now time.Time) {
	for h, cl := range a.claims {
		if !cl.expires.IsZero() && !now.Before(cl.expires) {
			delete(a.claims, h)
			if a.byKey[cl.key] == h {
				delete(a.byKey, cl.key)
			}
		}
	}
}
