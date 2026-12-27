// Package mcp is the plugin for access requests. It serves an MCP server to each
// box, where agents ask for DNS names, and has a person approve or deny that.
// See docs/specs/access-requests.md.
package mcp

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// retryAfter is how long after a failed sync the plugin tries again.
const retryAfter = 5 * time.Second

// Plugin is a core.Plugin.
type Plugin struct {
	store     *Store
	objects   core.Objects
	firewall  core.Firewall
	boxes     core.Boxes
	approvers Approvers

	servers map[string]net.Listener // by box; only sync uses it
	wake    chan struct{}           // signals sync when a box or object changes

	decideMu sync.Mutex // serializes decisions on requests
	waitMu   sync.Mutex
	decided  chan struct{} // closed when a request is decided
}

// New returns the plugin. approvers use the page; nil: there is none.
func New(store *Store, objects core.Objects, firewall core.Firewall, boxes core.Boxes, approvers Approvers) *Plugin {
	p := &Plugin{
		store: store, objects: objects, firewall: firewall, boxes: boxes, approvers: approvers,
		servers: map[string]net.Listener{},
		wake:    make(chan struct{}, 1),
	}
	if approvers != nil {
		approvers.RegisterPage(api.Approve, RequestsPath)
	}
	objects.Observe(core.Observer{
		Remove:  store.forget,
		Changed: func(*core.Event) error { p.notify(); return nil },
	})
	boxes.Observe(func(string, api.State) { p.notify() })
	return p
}

func (p *Plugin) notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Plugin) Routes(api, pages *http.ServeMux) {
	api.HandleFunc("GET /v1/requests", httpapi.JSON(p.listRequests))
	api.HandleFunc("POST /v1/requests/{id}/approve", httpapi.JSON(p.decideRequest(true)))
	api.HandleFunc("POST /v1/requests/{id}/deny", httpapi.JSON(p.decideRequest(false)))
	if p.approvers == nil {
		return
	}
	for _, path := range []string{RequestsPath, RequestsPath + "/{id}"} {
		pages.HandleFunc("GET "+path, p.page(p.showPage))
		pages.HandleFunc("POST "+path, p.page(p.changePage))
	}
}

// Run serves the boxes' MCP servers.
func (p *Plugin) Run(ctx context.Context) error {
	p.decideMu.Lock()
	err := p.resume()
	p.decideMu.Unlock()
	if err != nil {
		slog.Error("resuming the approvals of requests", "error", err)
	}
	defer p.closeAll()
	for {
		var retry <-chan time.Time
		if !p.sync() {
			retry = time.After(retryAfter)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-p.wake:
		case <-retry:
		}
	}
}

var _ core.Plugin = (*Plugin)(nil)
