package server

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/render"
)

// boxInfo is the box.json of box name.
func (s *Server) boxInfo(name string) ([]core.File, error) {
	rules, _, err := s.Firewall.Rules(conf.TenantOf(name))
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(boxInfoForEndpoints(name, s.Domain, s.activeEndpoints(), core.Exposed(rules, name)))
	if err != nil {
		return nil, err
	}
	return []core.File{{Path: "/run/cyac/box.json", Mode: 0o644, DirMode: 0o755, Data: append(data, '\n')}}, nil
}

// boxInfoForEndpoints builds BoxInfo for box name and the rules to it across
// all active endpoints, preferring non-.internal hosts and then remote edges
// for each port's primary Host and URL.
func boxInfoForEndpoints(name, domain string, endpoints []endpoint, rules []core.Rule) api.BoxInfo {
	info := api.BoxInfo{Name: conf.NameOf(name), Tenant: conf.TenantOf(name), Domain: domain, Internal: conf.NameOf(name) + "." + render.Domain, Ports: map[string]api.BoxPort{}}
	type candidate struct {
		host, url, edge string
		port            int
		rank            int // 0: public remote, 1: public local, 2: internal remote, 3: internal local
	}
	ports := map[string][]candidate{}
	for _, ep := range endpoints {
		ep.each(rules, func(r core.Rule, h string) {
			rank := 0
			if isInternalHost(h) {
				rank += 2
			}
			if ep.Name == proxy.LocalEdge {
				rank++
			}
			ports[r.Name] = append(ports[r.Name], candidate{host: h, url: ep.url(h) + "/", edge: ep.Name, port: r.To.Port, rank: rank})
		})
	}
	for n, cands := range ports {
		slices.SortFunc(cands, func(a, b candidate) int {
			return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.edge, b.edge))
		})
		hosts := make([]string, len(cands))
		urls := make([]string, len(cands))
		for i, c := range cands {
			hosts[i], urls[i] = c.host, c.url
		}
		bp := api.BoxPort{Port: cands[0].port, Host: hosts[0], URL: urls[0]}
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
