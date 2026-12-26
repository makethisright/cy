package panel

import (
	"fmt"
	"net/http"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/httpapi"
)

// Credentials are what boxes get if their images declare them. An empty box
// stands for every box of the tenant.
type Credentials interface {
	List(tenant string) ([]api.Credential, error)                   // without values
	Slots(box string) ([]api.CredentialSlot, error)                 // those that box's image declares; nil if box has no disk yet
	Set(tenant, box, name string, value []byte, replace bool) error // fails if it exists, unless replace is set
	Remove(tenant, box, name string) error
}

// Credential is the request body for removing a credential.
type Credential struct {
	Tenant string `json:"tenant"`
	Box    string `json:"box"` // short name; empty for every box
	Name   string `json:"name"`
}

// NewCredential is the request body for setting a credential.
type NewCredential struct {
	Credential
	Value   string `json:"value"`
	Replace bool   `json:"replace"`
}

// scope returns who sent the request for c, and the full name of its box.
func (c Credential) scope(by map[string]string) (who, box string, err error) {
	who = by[c.Tenant]
	switch {
	case who == "":
		return "", "", errNotFound
	case c.Box == "":
		return who, "", nil
	case !conf.ValidName(c.Box):
		return "", "", fmt.Errorf("invalid name %q", c.Box)
	}
	return who, conf.FullName(c.Box, c.Tenant), nil
}

func (p *Plugin) setCredential(r *http.Request, by map[string]string) error {
	req, err := httpapi.Decode[NewCredential](r.Body)
	if err != nil {
		return err
	}
	who, box, err := req.scope(by)
	if err != nil {
		return err
	}
	err = p.creds.Set(req.Tenant, box, req.Name, []byte(req.Value), req.Replace)
	done(err, "credential set", "by", who, "tenant", req.Tenant, "box", box, "credential", req.Name)
	return err
}

func (p *Plugin) removeCredential(r *http.Request, by map[string]string) error {
	req, err := httpapi.Decode[Credential](r.Body)
	if err != nil {
		return err
	}
	who, box, err := req.scope(by)
	if err != nil {
		return err
	}
	err = p.creds.Remove(req.Tenant, box, req.Name)
	done(err, "credential removed", "by", who, "tenant", req.Tenant, "box", box, "credential", req.Name)
	return err
}
