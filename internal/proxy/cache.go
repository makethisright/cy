package proxy

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

const (
	refreshEvery = 5 * time.Second
	// refreshTimeout leaves time to try again before staleAfter. Another try
	// can use another connection to the source.
	refreshTimeout = 4 * time.Second
	// staleAfter is how long the proxy trusts what it last got from the
	// source: a few missed refreshes, so a grant that was removed can't
	// outlive a source that stopped answering.
	staleAfter = 15 * time.Second
)

// Cache has what the source of a site last answered.
type Cache struct {
	link.Site
	source link.Source

	refreshMu sync.Mutex
	tried     time.Time // end of the last refresh
	failing   bool      // the last refresh failed

	mu     sync.RWMutex
	fresh  time.Time             // start of the last successful refresh
	ports  map[string]link.Port  // by host
	tokens map[string]link.Token // by ID
	grants []auth.Grant
	pages  bool
}

func NewCache(site link.Site, src link.Source) *Cache { return &Cache{Site: site, source: src} }

// Run keeps c up to date until ctx ends.
func (c *Cache) Run(ctx context.Context) {
	t := time.NewTicker(refreshEvery)
	defer t.Stop()
	for {
		c.refreshMu.Lock()
		c.refresh(ctx)
		c.refreshMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// refresh asks the source for its state. The caller has refreshMu.
func (c *Cache) refresh(ctx context.Context) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	st, err := c.source.State(ctx)
	c.tried = time.Now()
	if failing := err != nil; failing != c.failing {
		c.failing = failing
		if failing {
			slog.Warn("the source doesn't answer", "site", c.Domain, "error", err)
		} else {
			slog.Info("the source answers again", "site", c.Domain)
		}
	}
	if err == nil {
		c.setState(st, start)
	}
}

func (c *Cache) setState(st link.State, fresh time.Time) {
	ports := make(map[string]link.Port, len(st.Ports))
	for _, p := range st.Ports {
		ports[c.Host(p.Box, p.Name)] = p
	}
	tokens := make(map[string]link.Token, len(st.Tokens))
	for _, t := range st.Tokens {
		tokens[t.ID] = t
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ports, c.tokens, c.grants, c.pages, c.fresh = ports, tokens, st.Grants, st.Pages, fresh
}

// port returns the port at host, if it is exposed.
func (c *Cache) port(host string) (p link.Port, ok bool) {
	host = auth.Hostname(host)
	c.find(func() bool { p, ok = c.ports[host]; return ok })
	return p, ok
}

// Token returns when the token of identity id expires, if it works.
func (c *Cache) Token(id string) (expires time.Time, ok bool) {
	c.find(func() bool {
		t, has := c.tokens[id]
		expires, ok = t.Expires, has && auth.Live(t.Expires)
		return ok
	})
	return expires, ok
}

// opens reports whether one of who has a grant to open p.
func (c *Cache) opens(who []auth.Identity, p link.Port) (ok bool) {
	c.find(func() bool {
		ok = slices.ContainsFunc(c.grants, func(g auth.Grant) bool {
			_, has := g.Holder(who)
			return has && auth.Live(g.Expires) && g.Opens(p.Tenant, p.Box, p.Name)
		})
		return ok
	})
	return ok
}

func (c *Cache) hasPages() (ok bool) {
	c.find(func() bool { ok = c.pages; return ok })
	return ok
}

// find runs fn on what the source last answered, unless that is stale. What fn
// doesn't find may be new since, so find then asks the source again, at most
// once a second, and repeats it.
func (c *Cache) find(fn func() bool) {
	try := func() bool {
		c.mu.RLock()
		defer c.mu.RUnlock()
		return time.Since(c.fresh) <= staleAfter && fn()
	}
	if try() {
		return
	}
	c.refreshMu.Lock()
	if time.Since(c.tried) > time.Second {
		c.refresh(context.Background())
	}
	c.refreshMu.Unlock()
	try()
}
