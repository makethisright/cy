package server

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/render"
)

const (
	boxFileRefresh = time.Minute
	credentialDir  = "/run/cyac/credentials"
)

type boxFile struct {
	path      string
	mode, dir os.FileMode
	data      string
}

type boxFileWrite struct {
	data string
	at   time.Time
	ok   bool
	err  string
}

// SyncBoxFiles writes each running box's box.json and requested credentials,
// and removes credentials the box no longer gets.
func (s *Server) SyncBoxFiles() {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	c, _, err := s.State.Load()
	if err != nil {
		slog.Error("box files", "err", err)
		return
	}
	routes, err := s.State.Exposed()
	if err != nil {
		slog.Error("box files", "err", err)
		return
	}
	var wg sync.WaitGroup
	for name := range c.Boxes {
		if s.state(conf.KindBox, name).Phase != api.Running {
			continue
		}
		files := s.boxFiles(name, routes[name])
		wg.Go(func() {
			for _, f := range files {
				s.syncBoxFile(name, f)
			}
			s.dropBoxFiles(name, files)
		})
	}
	wg.Wait()
}

func (s *Server) boxFiles(name string, r proxy.Route) []boxFile {
	data, err := json.Marshal(boxInfoForEndpoints(name, s.Domain, s.activeEndpoints(), r))
	if err != nil {
		return nil
	}
	files := []boxFile{{"/run/cyac/box.json", 0o644, 0o755, string(data) + "\n"}}
	img := s.Run.Image(name)
	if img == nil {
		return files
	}
	for _, c := range img.Credentials {
		data, ok, err := s.Credentials.For(conf.TenantOf(name), name, c)
		if err != nil {
			slog.Error("credential", "box", name, "name", c, "err", err)
		}
		if ok {
			files = append(files, boxFile{credentialDir + "/" + c, 0o600, 0o700, string(data)})
		}
	}
	return files
}

func (s *Server) setBoxFile(name, path string, w boxFileWrite) (prev boxFileWrite) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.files == nil {
		s.files = map[string]map[string]boxFileWrite{}
	}
	if s.files[name] == nil {
		s.files[name] = map[string]boxFileWrite{}
	}
	prev = s.files[name][path]
	s.files[name][path] = w
	return prev
}

func (s *Server) syncBoxFile(name string, f boxFile) {
	s.stateMu.Lock()
	last := s.files[name][f.path]
	s.stateMu.Unlock()
	if last.ok && last.data == f.data && time.Since(last.at) < boxFileRefresh {
		return
	}
	if err := s.writeBoxFile(name, f); err != nil {
		// Record the attempted path (ok=false) so a later removal still sends
		// DELETE in case the guest committed the write after our timeout.
		msg := err.Error()
		if prev := s.setBoxFile(name, f.path, boxFileWrite{err: msg}); prev.err != msg {
			slog.Warn("box file not written", "box", name, "file", f.path, "err", err)
		}
		return
	}
	if !last.ok || last.data != f.data {
		slog.Info("wrote box file", "box", name, "file", f.path)
	}
	s.setBoxFile(name, f.path, boxFileWrite{data: f.data, at: time.Now(), ok: true})
}

func (s *Server) dropBoxFiles(name string, keep []boxFile) {
	s.stateMu.Lock()
	var drop []string
	for path := range s.files[name] {
		if !slices.ContainsFunc(keep, func(f boxFile) bool { return f.path == path }) {
			drop = append(drop, path)
		}
	}
	s.stateMu.Unlock()
	for _, path := range drop {
		if err := s.removeBoxFile(name, path); err != nil {
			slog.Warn("box file not removed", "box", name, "file", path, "err", err)
			continue
		}
		slog.Info("removed box file", "box", name, "file", path)
		s.stateMu.Lock()
		delete(s.files[name], path)
		s.stateMu.Unlock()
	}
}

// boxInfoForEndpoints builds BoxInfo for box name across all active endpoints,
// preferring non-.internal hosts and then remote edges for each port's primary
// Host and URL.
func boxInfoForEndpoints(name, domain string, endpoints []endpoint, r proxy.Route) api.BoxInfo {
	info := api.BoxInfo{Name: conf.NameOf(name), Tenant: conf.TenantOf(name), Domain: domain, Internal: conf.NameOf(name) + "." + render.Domain, Ports: map[string]api.BoxPort{}}
	type candidate struct {
		host, url, edge string
		rank            int // 0: public remote, 1: public local, 2: internal remote, 3: internal local
	}
	for n, port := range r.Ports {
		var cands []candidate
		for _, ep := range endpoints {
			if !r.OnEdge(n, ep.Name) {
				continue
			}
			if h, ok := ep.hostFor(name, n); ok && h != "" {
				rank := 0
				if isInternalHost(h) {
					rank += 2
				}
				if ep.Name == proxy.LocalEdge {
					rank++
				}
				cands = append(cands, candidate{host: h, url: ep.url(h) + "/", edge: ep.Name, rank: rank})
			}
		}
		if len(cands) == 0 {
			continue
		}
		slices.SortFunc(cands, func(a, b candidate) int {
			return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.edge, b.edge))
		})
		hosts := make([]string, len(cands))
		urls := make([]string, len(cands))
		for i, c := range cands {
			hosts[i], urls[i] = c.host, c.url
		}
		bp := api.BoxPort{Port: port, Host: hosts[0], URL: urls[0]}
		if len(hosts) > 1 {
			bp.Hosts, bp.URLs = hosts, urls
		}
		info.Ports[n] = bp
	}
	return info
}

func isInternalHost(h string) bool {
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return h == "internal" || strings.HasSuffix(h, ".internal")
}

func (s *Server) writeBoxFile(name string, f boxFile) error {
	rt, m := s.Run.Running(name)
	if rt == nil {
		return fmt.Errorf("%s is not running", name)
	}
	return rt.WriteFile(m, f.path, f.mode, f.dir, []byte(f.data))
}

func (s *Server) removeBoxFile(name, path string) error {
	rt, m := s.Run.Running(name)
	if rt == nil {
		return fmt.Errorf("%s is not running", name)
	}
	return rt.RemoveFile(m, path)
}
