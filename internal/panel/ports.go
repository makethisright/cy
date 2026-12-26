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
	// Replace allows changing a port that the box already has.
	Replace bool `json:"replace"`
}

func (p *Plugin) endpoints() []string {
	if ep, ok := p.admins.(interface{ Endpoints() []string }); ok {
		return ep.Endpoints()
	}
	return nil
}

// exposePort serves a named port of a box at an endpoint. A name has one number,
// and is public or not, at all of its endpoints, as with cradle expose. So with
// Replace, the change is for all of them.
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
	if len(eps) == 0 {
		return errors.New("no endpoints are configured on this host")
	}
	if req.Endpoint == "" {
		req.Endpoint = eps[0]
	} else if !slices.Contains(eps, req.Endpoint) {
		return fmt.Errorf("unknown endpoint %q", req.Endpoint)
	}
	err = core.UpdateRules(p.firewall, conf.TenantOf(box), func(all []core.Rule) (add, remove []core.Rule, err error) {
		add = []core.Rule{core.Expose(req.Endpoint, box, req.Name, req.Port, req.Public)}
		for _, old := range core.Exposed(all, box) {
			rule := core.Expose(old.From.Name, box, req.Name, req.Port, req.Public)
			if old.Name != req.Name || old == rule {
				continue
			}
			if !req.Replace {
				return nil, nil, fmt.Errorf("%s already has port %s with other settings, at endpoint %s", box, req.Name, old.From.Name)
			}
			remove = append(remove, old)
			if !slices.Contains(add, rule) {
				add = append(add, rule)
			}
		}
		return add, remove, nil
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
