package panel

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

type portRequest struct {
	Name     string `json:"name"`
	Port     int    `json:"port"`
	Endpoint string `json:"endpoint"`
	Public   bool   `json:"public"`
}

func (p *Plugin) endpoints() []string {
	if ep, ok := p.admins.(interface{ Endpoints() []string }); ok {
		return ep.Endpoints()
	}
	return nil
}

// exposePort exposes a named port of a box on an endpoint.
func (p *Plugin) exposePort(r *http.Request, by map[string]string) error {
	box := r.PathValue("name")
	who := by[conf.TenantOf(box)]
	if who == "" {
		return errNotFound
	}
	req, err := httpapi.Decode[portRequest](r.Body)
	if err != nil {
		return err
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Endpoint = strings.TrimSpace(req.Endpoint)
	if req.Name == "" {
		return errors.New("enter a port name")
	}
	if req.Port < 1 || req.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	eps := p.endpoints()
	if req.Endpoint == "" {
		if len(eps) == 0 {
			return errors.New("no endpoints are configured on this host")
		}
		req.Endpoint = eps[0]
	} else if len(eps) > 0 && !slices.Contains(eps, req.Endpoint) {
		return fmt.Errorf("unknown endpoint %q", req.Endpoint)
	}
	rule := core.Expose(req.Endpoint, box, req.Name, req.Port, req.Public)
	err = core.UpdateRules(p.firewall, conf.TenantOf(box), func(all []core.Rule) (add, remove []core.Rule, err error) {
		for _, old := range all {
			if old.From == rule.From && old.To.Kind == conf.KindBox && old.To.Name == box && old.Name == req.Name {
				remove = append(remove, old)
			}
		}
		return []core.Rule{rule}, remove, nil
	})
	done(err, "port exposed", "by", who, "box", box, "name", req.Name, "port", req.Port, "endpoint", req.Endpoint, "public", req.Public)
	return err
}

// unexposePort removes an exposed port of a box from an endpoint (or all endpoints if empty).
func (p *Plugin) unexposePort(r *http.Request, by map[string]string) error {
	box := r.PathValue("name")
	who := by[conf.TenantOf(box)]
	if who == "" {
		return errNotFound
	}
	req, err := httpapi.Decode[portRequest](r.Body)
	if err != nil {
		return err
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Endpoint = strings.TrimSpace(req.Endpoint)
	if req.Name == "" {
		return errors.New("enter a port name")
	}
	err = core.UpdateRules(p.firewall, conf.TenantOf(box), func(all []core.Rule) (add, remove []core.Rule, err error) {
		for _, old := range core.Exposed(all, box) {
			if old.Name == req.Name && (req.Endpoint == "" || old.From.Name == req.Endpoint) {
				remove = append(remove, old)
			}
		}
		if len(remove) == 0 {
			return nil, nil, httpapi.Error{Code: http.StatusNotFound, Err: fmt.Errorf("port %q is not exposed", req.Name)}
		}
		return nil, remove, nil
	})
	done(err, "port unexposed", "by", who, "box", box, "name", req.Name, "endpoint", req.Endpoint)
	return err
}
