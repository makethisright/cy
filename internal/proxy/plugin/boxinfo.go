package plugin

import (
	"encoding/json"
	"strings"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/render"
)

// files is the box.json of a box.
func (p *Plugin) files(box string) ([]core.File, error) {
	rules, _, err := p.firewall.Rules(conf.TenantOf(box))
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(p.boxInfo(box, core.Exposed(rules, box)))
	if err != nil {
		return nil, err
	}
	files := []core.File{{Path: "/run/cyac/box.json", Mode: 0o644, DirMode: 0o755, Data: append(data, '\n')}}
	if len(p.caPEM) > 0 {
		files = append(files, core.File{Path: agent.InternalCAPath, Mode: 0o644, DirMode: 0o755, Data: p.caPEM})
	}
	return files, nil
}

func (p *Plugin) boxInfo(name string, rules []core.Rule) api.BoxInfo {
	info := api.BoxInfo{Name: conf.NameOf(name), Tenant: conf.TenantOf(name), Internal: conf.NameOf(name) + "." + render.Domain, Ports: map[string]api.BoxPort{}}
	if len(p.endpoints) > 0 {
		info.Domain = p.endpoints[0].Domain
	}
	for _, internal := range []bool{false, true} {
		p.each(rules, func(e Endpoint, r core.Rule, h string) {
			if strings.HasSuffix(h, ".internal") != internal {
				return
			}
			b := info.Ports[r.Name]
			b.Port, b.Hosts, b.URLs = r.To.Port, append(b.Hosts, h), append(b.URLs, e.URL(h, "/"))
			info.Ports[r.Name] = b
		})
	}
	for n, b := range info.Ports {
		if b.Host, b.URL = b.Hosts[0], b.URLs[0]; len(b.Hosts) == 1 {
			b.Hosts, b.URLs = nil, nil
		}
		info.Ports[n] = b
	}
	return info
}
